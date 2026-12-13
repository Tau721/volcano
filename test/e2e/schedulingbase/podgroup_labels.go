/*
Copyright 2026 The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package schedulingbase

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vcbatch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	vcscheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	e2eutil "volcano.sh/volcano/test/e2e/util"
)

// A workload whose Pods carry per-Pod labels used to make every Pod rewrite the
// same PodGroup with its own label set. The concurrent updates fought over the
// object, so Pods could wait a long time for their group-name annotation and
// therefore for scheduling. The PodGroup must converge on the labels every Pod
// shares instead.
var _ = Describe("PodGroup labels E2E Test", func() {
	It("converges Pods with per-pod labels and schedules them", func() {
		ctx := e2eutil.InitTestContext(e2eutil.Options{})
		defer e2eutil.CleanupTestContext(ctx)

		// An inert, unsupported owner kind stands in for a custom workload
		// controller: the pg-controller derives the PodGroup name from the owner
		// UID and falls back to the labels shared by sibling Pods.
		isController := true
		owner, err := ctx.Kubeclient.CoreV1().ConfigMaps(ctx.Namespace).Create(context.TODO(), &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "podgroup-owner", Namespace: ctx.Namespace},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred(), "failed to create owner configmap")
		ownerRef := metav1.OwnerReference{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       owner.Name,
			UID:        owner.UID,
			Controller: &isController,
		}

		const (
			podCount  = 10
			sharedKey = "e2e.example.com/workload"
			uniqueKey = "e2e.example.com/pod-id"
		)
		req := v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("100m"),
			v1.ResourceMemory: resource.MustParse("128Mi"),
		}

		pods := make([]*v1.Pod, 0, podCount)
		for i := 0; i < podCount; i++ {
			name := fmt.Sprintf("pod-%d", i)
			pods = append(pods, e2eutil.CreatePod(ctx, e2eutil.PodSpec{
				Name:            name,
				Req:             req,
				SchedulerName:   e2eutil.SchedulerName,
				OwnerReferences: []metav1.OwnerReference{ownerRef},
				Labels: map[string]string{
					sharedKey: "shared",
					uniqueKey: name,
				},
			}))
		}

		podGroupName := vcbatch.PodgroupNamePrefix + string(owner.UID)

		By("waiting for the auto-created PodGroup")
		Eventually(func() error {
			_, err := ctx.Vcclient.SchedulingV1beta1().PodGroups(ctx.Namespace).Get(context.TODO(), podGroupName, metav1.GetOptions{})
			return err
		}, e2eutil.TwoMinute, 100*time.Millisecond).Should(Succeed(), "PodGroup %s was not created", podGroupName)

		By("waiting for every Pod to be bound to the PodGroup")
		Eventually(func() error {
			for _, pod := range pods {
				got, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				if assigned := got.Annotations[vcscheduling.KubeGroupNameAnnotationKey]; assigned != podGroupName {
					return fmt.Errorf("pod %s has PodGroup annotation %q, want %q", pod.Name, assigned, podGroupName)
				}
			}
			return nil
		}, e2eutil.TwoMinute, 100*time.Millisecond).Should(Succeed())

		By("waiting for PodGroup labels to converge on the shared set")
		Eventually(func() map[string]string {
			got, err := ctx.Vcclient.SchedulingV1beta1().PodGroups(ctx.Namespace).Get(context.TODO(), podGroupName, metav1.GetOptions{})
			if err != nil {
				return nil
			}
			return got.Labels
		}, e2eutil.TwoMinute, 100*time.Millisecond).Should(Equal(map[string]string{sharedKey: "shared"}),
			"PodGroup labels must only contain labels shared by every Pod")

		By("waiting for every Pod to be scheduled")
		Eventually(func() error {
			for _, pod := range pods {
				got, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				scheduled := false
				for _, condition := range got.Status.Conditions {
					if condition.Type == v1.PodScheduled && condition.Status == v1.ConditionTrue {
						scheduled = true
						break
					}
				}
				if !scheduled {
					return fmt.Errorf("pod %s is not scheduled", pod.Name)
				}
			}
			return nil
		}, e2eutil.TwoMinute, 200*time.Millisecond).Should(Succeed())
	})
})
