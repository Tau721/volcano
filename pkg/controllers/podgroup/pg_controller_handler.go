/*
Copyright 2019 The Volcano Authors.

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

package podgroup

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/helpers"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/util"
)

const (
	controllerRevisionHashLabelKey = "controller-revision-hash"
	podTemplateHashLabelKey        = "pod-template-hash"
	controllerUIDLabelKey          = "controller-uid"
	legacyJobNameLabelKey          = "job-name"
	statefulSetPodNameLabelKey     = "statefulset.kubernetes.io/pod-name"
	podIndexLabelKey               = "apps.kubernetes.io/pod-index"
)

var podGroupExcludedPodLabelPrefixes = []string{
	"batch.kubernetes.io/",
}

// podOwnerUIDIndex keys Pods by their controller owner UID so the PodGroup
// controller can find a Pod's siblings without scanning a namespace.
const podOwnerUIDIndex = "volcano.sh/pg-controller-owner-uid"

func podOwnerUIDIndexFunc(obj interface{}) ([]string, error) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		return nil, nil
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.UID == "" {
		return nil, nil
	}
	return []string{string(owner.UID)}, nil
}

type podRequest struct {
	podName      string
	podNamespace string
}

type metadataForMergePatch struct {
	Metadata annotationForMergePatch `json:"metadata"`
}

type annotationForMergePatch struct {
	Annotations map[string]string `json:"annotations"`
}

func (pg *pgcontroller) addPod(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		klog.Errorf("Failed to convert %v to v1.Pod", obj)
		return
	}

	req := podRequest{
		podName:      pod.Name,
		podNamespace: pod.Namespace,
	}

	pg.queue.Add(req)
}

// updatePod re-syncs an automatically managed PodGroup only when Pod labels
// change. Status and other frequent Pod updates must not cause controller work.
func (pg *pgcontroller) updatePod(oldObj, newObj interface{}) {
	oldPod, ok := oldObj.(*v1.Pod)
	if !ok {
		klog.Errorf("Failed to convert old object %v to v1.Pod", oldObj)
		return
	}
	newPod, ok := newObj.(*v1.Pod)
	if !ok {
		klog.Errorf("Failed to convert new object %v to v1.Pod", newObj)
		return
	}
	if reflect.DeepEqual(oldPod.Labels, newPod.Labels) {
		return
	}
	pg.addPod(newPod)
}

func (pg *pgcontroller) addReplicaSet(obj interface{}) {
	rs, ok := obj.(*appsv1.ReplicaSet)
	if !ok {
		klog.Errorf("Failed to convert %v to appsv1.ReplicaSet", obj)
		return
	}

	if *rs.Spec.Replicas == 0 {
		pgName := batchv1alpha1.PodgroupNamePrefix + string(rs.UID)
		klog.V(4).Infof("Delete podgroup %s for replicaset %s/%s spec.replicas == 0",
			pgName, rs.Namespace, rs.Name)
		err := pg.vcClient.SchedulingV1beta1().PodGroups(rs.Namespace).Delete(context.TODO(), pgName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			klog.Errorf("Failed to delete PodGroup <%s/%s>: %v", rs.Namespace, pgName, err)
		}
	}

	// In the rolling upgrade scenario, the addReplicasSet(replicas=0) event may be received before
	// the updateReplicaSet(replicas=1) event. In this event, need to create PodGroup for the pod.
	if *rs.Spec.Replicas > 0 {
		selector := metav1.LabelSelector{MatchLabels: rs.Spec.Selector.MatchLabels}
		podList, err := pg.kubeClient.CoreV1().Pods(rs.Namespace).List(context.TODO(),
			metav1.ListOptions{LabelSelector: metav1.FormatLabelSelector(&selector)})
		if err != nil {
			klog.Errorf("Failed to list pods for ReplicaSet %s: %v", klog.KObj(rs), err)
			return
		}
		if podList != nil && len(podList.Items) > 0 {
			pod := podList.Items[0]
			klog.V(4).Infof("Try to create or update podgroup for pod %s", klog.KObj(&pod))
			if !slices.Contains(pg.schedulerNames, pod.Spec.SchedulerName) {
				klog.V(4).Infof("Pod %s field SchedulerName is not matched", klog.KObj(&pod))
				return
			}
			// If the pod is already associated with a podgroup, skip creating a new one.
			if pgName := pod.Annotations[scheduling.KubeGroupNameAnnotationKey]; pgName != "" {
				klog.V(4).Infof("Pod %s is already associated with a podgroup %s", klog.KObj(&pod), pgName)
				return
			}
			// In the upgrade scenario, need to synchronize and update the podgroup-related information.
			// For example, if you update `scheduling.volcano.sh/group-min-member: "2"`, the podgroup's `minMember` needs to be updated to 2.
			err := pg.createOrUpdateNormalPodPG(&pod)
			if err != nil {
				klog.Errorf("Failed to create or update PodGroup for pod %s: %v", klog.KObj(&pod), err)
			}
		}
	}
}

func (pg *pgcontroller) updateReplicaSet(oldObj, newObj interface{}) {
	pg.addReplicaSet(newObj)
}

func (pg *pgcontroller) addStatefulSet(obj interface{}) {
	sts, ok := obj.(*appsv1.StatefulSet)
	if !ok {
		klog.Errorf("Failed to convert %v to appsv1.StatefulSet", obj)
		return
	}

	if *sts.Spec.Replicas == 0 {
		pgName := batchv1alpha1.PodgroupNamePrefix + string(sts.UID)
		err := pg.vcClient.SchedulingV1beta1().PodGroups(sts.Namespace).Delete(context.TODO(), pgName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			klog.Errorf("Failed to delete PodGroup <%s/%s>: %v", sts.Namespace, pgName, err)
		}
	}

	// In the rolling upgrade scenario, the addStatefulSet(replicas=0) event may be received before
	// the updateStatefulSet(replicas=1) event, and after the addPod event for the new created pod.
	// In this event, need to create PodGroup for the pod.
	if *sts.Spec.Replicas > 0 {
		matchLabels := make(map[string]string, len(sts.Spec.Selector.MatchLabels)+1)
		for k, v := range sts.Spec.Selector.MatchLabels {
			matchLabels[k] = v
		}
		matchLabels[controllerRevisionHashLabelKey] = sts.Status.UpdateRevision
		selector := metav1.LabelSelector{MatchLabels: matchLabels}
		labelSelector, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil {
			klog.Errorf("Failed to convert label selector for StatefulSet <%s/%s>: %v", sts.Namespace, sts.Name, err)
			return
		}
		pods, err := pg.podInformer.Lister().List(labelSelector)
		if err != nil {
			klog.Errorf("Failed to list pods for StatefulSet <%s/%s>: %v", sts.Namespace, sts.Name, err)
			return
		}
		if len(pods) > 0 {
			pod := pods[0]
			klog.V(4).Infof("Try to create or update podgroup for pod %s/%s when statefulset add or update", pod.Namespace, pod.Name)
			if !slices.Contains(pg.schedulerNames, pod.Spec.SchedulerName) {
				klog.V(4).Infof("Pod %s field SchedulerName is not matched", klog.KObj(pod))
				return
			}

			// If the pod is already associated with a podgroup, skip creating a new one. This scenario is applicable to LeaderWorkerSet,
			// which will create podgroups by itself, and Volcano does not need to create a podgroup for statefulset.
			if pgName := pod.Annotations[scheduling.KubeGroupNameAnnotationKey]; pgName != "" {
				klog.V(4).Infof("Pod %s is already associated with a podgroup %s", klog.KObj(pod), pgName)
				return
			}

			err := pg.createOrUpdateNormalPodPG(pod)
			if err != nil {
				klog.Errorf("Failed to create or update PodGroup for pod <%s/%s>: %v", pod.Namespace, pod.Name, err)
			}
		}
	}
}

func (pg *pgcontroller) updateStatefulSet(oldObj, newObj interface{}) {
	pg.addStatefulSet(newObj)
}

func (pg *pgcontroller) updatePodAnnotations(pod *v1.Pod, pgName string) error {
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	if pod.Annotations[scheduling.KubeGroupNameAnnotationKey] == "" {
		patch := metadataForMergePatch{
			Metadata: annotationForMergePatch{
				Annotations: map[string]string{
					scheduling.KubeGroupNameAnnotationKey: pgName,
				},
			},
		}

		patchBytes, err := json.Marshal(&patch)
		if err != nil {
			klog.Errorf("Failed to json.Marshal pod annotation: %v", err)
			return err
		}

		if _, err := pg.kubeClient.CoreV1().Pods(pod.Namespace).Patch(context.TODO(), pod.Name, types.StrategicMergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			klog.Errorf("Failed to update pod <%s/%s>: %v", pod.Namespace, pod.Name, err)
			return err
		}
		klog.V(4).Infof("Bound Pod <%s/%s> to PodGroup <%s/%s>", pod.Namespace, pod.Name, pod.Namespace, pgName)
	} else {
		if pod.Annotations[scheduling.KubeGroupNameAnnotationKey] != pgName {
			klog.Errorf("normal pod %s/%s annotations %s value is not %s, but %s", pod.Namespace, pod.Name,
				scheduling.KubeGroupNameAnnotationKey, pgName, pod.Annotations[scheduling.KubeGroupNameAnnotationKey])
		}
	}
	return nil
}

func (pg *pgcontroller) getAnnotationsFromUpperRes(pod *v1.Pod) map[string]string {
	var annotations = make(map[string]string)

	for _, reference := range pod.OwnerReferences {
		if reference.Kind != "" && reference.Name != "" {
			tmp := make(map[string]string)
			switch reference.Kind {
			case "ReplicaSet":
				rs, err := pg.kubeClient.AppsV1().ReplicaSets(pod.Namespace).Get(context.TODO(), reference.Name, metav1.GetOptions{})
				if err != nil {
					klog.Errorf("Failed to get upper %s for Pod <%s/%s>: %v", reference.Kind, pod.Namespace, reference.Name, err)
					continue
				}
				tmp = rs.Annotations
			case "DaemonSet":
				ds, err := pg.kubeClient.AppsV1().DaemonSets(pod.Namespace).Get(context.TODO(), reference.Name, metav1.GetOptions{})
				if err != nil {
					klog.Errorf("Failed to get upper %s for Pod <%s/%s>: %v", reference.Kind, pod.Namespace, reference.Name, err)
					continue
				}
				tmp = ds.Annotations
			case "StatefulSet":
				ss, err := pg.kubeClient.AppsV1().StatefulSets(pod.Namespace).Get(context.TODO(), reference.Name, metav1.GetOptions{})
				if err != nil {
					klog.Errorf("Failed to get upper %s for Pod <%s/%s>: %v", reference.Kind, pod.Namespace, reference.Name, err)
					continue
				}
				tmp = ss.Annotations
			case "Job":
				job, err := pg.kubeClient.BatchV1().Jobs(pod.Namespace).Get(context.TODO(), reference.Name, metav1.GetOptions{})
				if err != nil {
					klog.Errorf("Failed to get upper %s for Pod <%s/%s>: %v", reference.Kind, pod.Namespace, reference.Name, err)
					continue
				}
				tmp = job.Annotations
			}

			for k, v := range tmp {
				if _, ok := annotations[k]; !ok {
					annotations[k] = v
				}
			}
		}
	}

	return annotations
}

func (pg *pgcontroller) getMinMemberFromUpperRes(upperAnnotations map[string]string, namespance, name string) int32 {
	minMember := int32(1)

	if minMemberAnno, ok := upperAnnotations[scheduling.VolcanoGroupMinMemberAnnotationKey]; ok {
		minMemberFromAnno, err := strconv.ParseInt(minMemberAnno, 10, 32)
		if err != nil {
			klog.Errorf("Failed to convert minMemberAnnotation of Pod owners <%s/%s> into number: %v, minMember remains as 1",
				namespance, name, err)
			return minMember
		}
		if minMemberFromAnno < 0 {
			klog.Errorf("minMemberAnnotation %d is not positive, minMember remains as 1", minMemberFromAnno)
			return minMember
		}
		minMember = int32(minMemberFromAnno)
	}

	return minMember
}

// Inherit annotations from upper resources.
func (pg *pgcontroller) inheritUpperAnnotations(upperAnnotations map[string]string, obj *scheduling.PodGroup) {
	if pg.inheritOwnerAnnotations {
		for k, v := range upperAnnotations {
			if strings.HasPrefix(k, scheduling.AnnotationPrefix) {
				obj.Annotations[k] = v
			}
		}
	}
}

// createNormalPodPGIfNotExist creates the PodGroup for a Pod when it is missing,
// then syncs the PodGroup labels and the Pod's group-name annotation.
//
//   - ReplicaSet / StatefulSet: their owner events call
//     createOrUpdateNormalPodPG in advance, so the PodGroup normally already
//     exists and is not created here.
//   - A ReplicaSet / StatefulSet Pod whose event is delivered before the owner
//     event also creates the PodGroup here.
//   - Other workload kinds (DaemonSet, Job, custom controllers): there is no
//     owner event handling here, so the PodGroup is created when their first
//     Pod is processed; later Pods do not create it.
//
// Labels are patched only when they differ, and the Pod always gets its
// group-name annotation afterwards.
func (pg *pgcontroller) createNormalPodPGIfNotExist(pod *v1.Pod) error {
	pgName := helpers.GeneratePodgroupName(pod)

	if _, err := pg.pgLister.PodGroups(pod.Namespace).Get(pgName); err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("Failed to get normal PodGroup for Pod <%s/%s>: %v",
				pod.Namespace, pod.Name, err)
			return err
		}

		podGroup := pg.buildPodGroupFromPod(pod, pgName)
		if _, err := pg.vcClient.SchedulingV1beta1().PodGroups(pod.Namespace).Create(context.TODO(), podGroup, metav1.CreateOptions{}); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				klog.Errorf("Failed to create normal PodGroup for Pod <%s/%s>: %v",
					pod.Namespace, pod.Name, err)
				return err
			}
			// Created concurrently; fall through to the label sync below.
			klog.V(4).Infof("PodGroup <%s/%s> already exists for Pod <%s/%s>",
				pod.Namespace, pgName, pod.Namespace, pod.Name)
		} else {
			klog.V(4).Infof("PodGroup <%s/%s> created for Pod <%s/%s>",
				pod.Namespace, pgName, pod.Namespace, pod.Name)
			return pg.updatePodAnnotations(pod, pgName)
		}
	}

	if err := pg.patchPodGroupLabels(pod, pgName); err != nil {
		return err
	}
	return pg.updatePodAnnotations(pod, pgName)
}

// patchPodGroupLabels replaces the PodGroup's labels with the ones derived from
// the Pod. A JSON patch carries no resourceVersion and touches only labels;
// unchanged labels are skipped.
func (pg *pgcontroller) patchPodGroupLabels(pod *v1.Pod, pgName string) error {
	desiredLabels := pg.podGroupLabels(pod)

	existing, err := pg.pgLister.PodGroups(pod.Namespace).Get(pgName)
	if err != nil && !apierrors.IsNotFound(err) {
		klog.Errorf("Failed to get normal PodGroup for Pod <%s/%s>: %v",
			pod.Namespace, pod.Name, err)
		return err
	}
	if err == nil && equalStringMap(desiredLabels, existing.Labels) {
		return nil
	}

	patch, err := json.Marshal([]map[string]interface{}{
		{"op": "add", "path": "/metadata/labels", "value": desiredLabels},
	})
	if err != nil {
		klog.Errorf("Failed to marshal PodGroup label patch for Pod <%s/%s>: %v",
			pod.Namespace, pod.Name, err)
		return err
	}
	if _, err := pg.vcClient.SchedulingV1beta1().PodGroups(pod.Namespace).Patch(context.TODO(), pgName, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		klog.Errorf("Failed to patch labels of PodGroup <%s/%s> for Pod <%s/%s>: %v",
			pod.Namespace, pgName, pod.Namespace, pod.Name, err)
		return err
	}
	klog.V(4).Infof("PodGroup <%s/%s> labels synced for Pod <%s/%s>",
		pod.Namespace, pgName, pod.Namespace, pod.Name)
	return nil
}

// When statefulSet is updated, its associated pod template may change.
// In such cases, we need to update the corresponding PodGroup simultaneously.
func (pg *pgcontroller) createOrUpdateNormalPodPG(pod *v1.Pod) error {
	pgName := helpers.GeneratePodgroupName(pod)

	if podGroup, err := pg.pgLister.PodGroups(pod.Namespace).Get(pgName); err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("Failed to get normal PodGroup for Pod <%s/%s>: %v",
				pod.Namespace, pod.Name, err)
			return err
		}

		newPodGroup := pg.buildPodGroupFromPod(pod, pgName)
		if _, err := pg.vcClient.SchedulingV1beta1().PodGroups(pod.Namespace).Create(context.TODO(), newPodGroup, metav1.CreateOptions{}); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				klog.Errorf("Failed to create normal PodGroup for Pod <%s/%s>: %v",
					pod.Namespace, pod.Name, err)
				return err
			} else {
				klog.V(4).Infof("PodGroup <%s/%s> already exists for Pod <%s/%s>",
					pod.Namespace, pgName, pod.Namespace, pod.Name)
			}
		} else {
			klog.V(4).Infof("PodGroup <%s/%s> created for Pod <%s/%s>",
				pod.Namespace, pgName, pod.Namespace, pod.Name)
		}
	} else {
		podGroupToUpdate := podGroup.DeepCopy()
		needUpdate := pg.shouldUpdateExistingPodGroup(podGroupToUpdate, pod)
		if needUpdate {
			_, err = pg.vcClient.SchedulingV1beta1().PodGroups(pod.Namespace).Update(context.TODO(), podGroupToUpdate, metav1.UpdateOptions{})
			if err != nil {
				klog.Errorf("Failed to update PodGroup <%s/%s>: %v", pod.Namespace, pgName, err)
				return err
			}
			klog.V(4).Infof("PodGroup <%s/%s> updated for Pod <%s/%s>", pod.Namespace, pgName, pod.Namespace, pod.Name)
		}
	}

	return pg.updatePodAnnotations(pod, pgName)
}

func (pg *pgcontroller) buildPodGroupFromPod(pod *v1.Pod, pgName string) *scheduling.PodGroup {
	var minMember = int32(1)
	var ownerAnnotations = make(map[string]string)
	if pg.inheritOwnerAnnotations {
		ownerAnnotations = pg.getAnnotationsFromUpperRes(pod)
		minMember = pg.getMinMemberFromUpperRes(ownerAnnotations, pod.Namespace, pod.Name)
	}
	minResources := util.CalTaskRequests(pod, minMember)
	obj := &scheduling.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       pod.Namespace,
			Name:            pgName,
			OwnerReferences: newPGOwnerReferences(pod),
			Annotations:     map[string]string{},
			Labels:          pg.podGroupLabels(pod),
		},
		Spec: scheduling.PodGroupSpec{
			MinMember:         minMember,
			PriorityClassName: pod.Spec.PriorityClassName,
			MinResources:      &minResources,
		},
		Status: scheduling.PodGroupStatus{
			Phase: scheduling.PodGroupPending,
		},
	}

	pg.inheritUpperAnnotations(ownerAnnotations, obj)
	// Individual annotations on pods would overwrite annotations inherited from upper resources.
	if queueName, ok := pod.Annotations[scheduling.QueueNameAnnotationKey]; ok {
		obj.Spec.Queue = queueName
	}

	if value, ok := pod.Annotations[scheduling.PodPreemptable]; ok {
		obj.Annotations[scheduling.PodPreemptable] = value
	}
	if value, ok := pod.Annotations[scheduling.CooldownTime]; ok {
		obj.Annotations[scheduling.CooldownTime] = value
	}
	if value, ok := pod.Annotations[scheduling.RevocableZone]; ok {
		obj.Annotations[scheduling.RevocableZone] = value
	}
	if value, ok := pod.Labels[scheduling.PodPreemptable]; ok {
		obj.Labels[scheduling.PodPreemptable] = value
	}
	if value, ok := pod.Labels[scheduling.CooldownTime]; ok {
		obj.Labels[scheduling.CooldownTime] = value
	}

	if value, found := pod.Annotations[scheduling.JDBMinAvailable]; found {
		obj.Annotations[scheduling.JDBMinAvailable] = value
	} else if value, found := pod.Annotations[scheduling.JDBMaxUnavailable]; found {
		obj.Annotations[scheduling.JDBMaxUnavailable] = value
	}

	// Parse and set NetworkTopology from Pod annotations
	if networkTopology := parseNetworkTopologyFromPod(pod); networkTopology != nil {
		obj.Spec.NetworkTopology = networkTopology

		highestTier := 1 // default value
		if networkTopology.HighestTierAllowed != nil {
			highestTier = *networkTopology.HighestTierAllowed
		}
		klog.V(4).Infof("Set NetworkTopology for PodGroup %s/%s: mode:%s, highestTier:%d",
			obj.Namespace, obj.Name, networkTopology.Mode, highestTier)
	}

	return obj
}

// podGroupLabels returns the labels an automatically managed PodGroup carries.
// It reads the controller owner's own labels and pod template labels so that
// every Pod of the same owner derives the same set. Custom workload kinds
// without a readable owner fall back to the labels common to all sibling Pods,
// and ownerless Pods to their own labels.
func (pg *pgcontroller) podGroupLabels(pod *v1.Pod) map[string]string {
	if workloadLabels, found := pg.workloadLabels(pod); found {
		return podGroupLabelsFromPod(workloadLabels)
	}
	if commonLabels, found := pg.commonSiblingLabels(pod); found {
		return podGroupLabelsFromPod(commonLabels)
	}
	return podGroupLabelsFromPod(pod.Labels)
}

// workloadLabels returns the labels of the Pod's workload: the controller
// owner's own labels merged with its pod template labels. Both describe the
// workload rather than a single Pod, so every Pod of the same owner derives the
// same set; pod template labels win on conflict because they describe the Pods
// themselves. Only ReplicaSet and StatefulSet are read: they are backed by the
// controller's informers, while other kinds would need an API GET on every
// reconcile. found is false for every other owner kind and for read failures.
func (pg *pgcontroller) workloadLabels(pod *v1.Pod) (map[string]string, bool) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil {
		return nil, false
	}
	groupVersion, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil {
		return nil, false
	}

	var ownerLabels, templateLabels map[string]string
	switch {
	case groupVersion.Group == "apps" && owner.Kind == "ReplicaSet":
		var rs *appsv1.ReplicaSet
		if pg.rsInformer != nil {
			rs, err = pg.rsInformer.Lister().ReplicaSets(pod.Namespace).Get(owner.Name)
		}
		if pg.rsInformer == nil || apierrors.IsNotFound(err) {
			rs, err = pg.kubeClient.AppsV1().ReplicaSets(pod.Namespace).Get(context.TODO(), owner.Name, metav1.GetOptions{})
		}
		if err != nil {
			logOwnerReadError(pod, owner, err)
			return nil, false
		}
		ownerLabels, templateLabels = rs.Labels, rs.Spec.Template.Labels
	case groupVersion.Group == "apps" && owner.Kind == "StatefulSet":
		var sts *appsv1.StatefulSet
		if pg.stsInformer != nil {
			sts, err = pg.stsInformer.Lister().StatefulSets(pod.Namespace).Get(owner.Name)
		}
		if pg.stsInformer == nil || apierrors.IsNotFound(err) {
			sts, err = pg.kubeClient.AppsV1().StatefulSets(pod.Namespace).Get(context.TODO(), owner.Name, metav1.GetOptions{})
		}
		if err != nil {
			logOwnerReadError(pod, owner, err)
			return nil, false
		}
		ownerLabels, templateLabels = sts.Labels, sts.Spec.Template.Labels
	default:
		return nil, false
	}

	merged := make(map[string]string, len(ownerLabels)+len(templateLabels))
	for key, value := range ownerLabels {
		merged[key] = value
	}
	for key, value := range templateLabels {
		merged[key] = value
	}
	return merged, true
}

func logOwnerReadError(pod *v1.Pod, owner *metav1.OwnerReference, err error) {
	if apierrors.IsNotFound(err) {
		klog.V(4).Infof("Owner %s <%s/%s> of Pod <%s/%s> not found", owner.Kind, pod.Namespace, owner.Name, pod.Namespace, pod.Name)
		return
	}
	klog.Errorf("Failed to get owner %s <%s/%s> of Pod <%s/%s>: %v", owner.Kind, pod.Namespace, owner.Name, pod.Namespace, pod.Name, err)
}

// commonSiblingLabels returns the labels shared by all Pods of the Pod's
// controller owner. It is the fallback for custom workload kinds whose pod
// template cannot be read: labels whose value differs between siblings are
// dropped, so per-Pod labels never reach the PodGroup. Pods already bound to
// another PodGroup do not narrow the result.
func (pg *pgcontroller) commonSiblingLabels(pod *v1.Pod) (map[string]string, bool) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.UID == "" {
		return nil, false
	}

	siblings := pg.getSiblingPods(pod, owner)
	if len(siblings) == 0 {
		return nil, false
	}

	pgName := helpers.GeneratePodgroupName(pod)
	common := make(map[string]string, len(pod.Labels))
	for key, value := range pod.Labels {
		common[key] = value
	}
	for _, sibling := range siblings {
		if sibling.Namespace != pod.Namespace || sibling.Name == pod.Name {
			continue
		}
		if assigned := sibling.Annotations[scheduling.KubeGroupNameAnnotationKey]; assigned != "" && assigned != pgName {
			continue
		}
		for key, value := range common {
			if siblingValue, found := sibling.Labels[key]; !found || siblingValue != value {
				delete(common, key)
			}
		}
		if len(common) == 0 {
			break
		}
	}
	return common, true
}

// getSiblingPods returns the Pods owned by the given controller owner. It uses
// the owner index and falls back to scanning the namespace when the index is
// unavailable.
func (pg *pgcontroller) getSiblingPods(pod *v1.Pod, owner *metav1.OwnerReference) []*v1.Pod {
	if pg.podOwnerIndexReady {
		objs, err := pg.podInformer.Informer().GetIndexer().ByIndex(podOwnerUIDIndex, string(owner.UID))
		if err == nil {
			siblings := make([]*v1.Pod, 0, len(objs))
			for _, obj := range objs {
				if sibling, ok := obj.(*v1.Pod); ok {
					siblings = append(siblings, sibling)
				}
			}
			return siblings
		}
		klog.Errorf("Failed to use the Pod owner index for Pod <%s/%s>, scanning the namespace: %v",
			pod.Namespace, pod.Name, err)
	}

	// The owner index is an optimization; scan the namespace instead of losing
	// the shared-label behavior when it is unavailable.
	pods, err := pg.podLister.Pods(pod.Namespace).List(labels.Everything())
	if err != nil {
		klog.Errorf("Failed to list Pods of owner %s <%s/%s>: %v",
			owner.Kind, pod.Namespace, owner.Name, err)
		return nil
	}

	siblings := make([]*v1.Pod, 0, len(pods))
	for _, sibling := range pods {
		if ref := metav1.GetControllerOf(sibling); ref != nil && ref.UID == owner.UID {
			siblings = append(siblings, sibling)
		}
	}
	return siblings
}

// podGroupLabelsFromPod returns a copy of the labels an automatically managed
// PodGroup inherits from its workload. Callers pass labels derived from the
// controller owner, from shared sibling Pod labels, or from the Pod itself.
//
// Controller-generated and per-pod labels are deliberately excluded: they
// either change across rollouts or distinguish replicas in one PodGroup, and
// therefore would make a PodGroup selector unstable.
func podGroupLabelsFromPod(labels map[string]string) map[string]string {
	filtered := make(map[string]string, len(labels))
	for key, value := range labels {
		if isPodGroupExcludedPodLabel(key) {
			continue
		}
		filtered[key] = value
	}
	return filtered
}

func isPodGroupExcludedPodLabel(labelKey string) bool {
	switch labelKey {
	case podTemplateHashLabelKey,
		controllerRevisionHashLabelKey,
		controllerUIDLabelKey,
		legacyJobNameLabelKey,
		statefulSetPodNameLabelKey,
		podIndexLabelKey:
		return true
	}

	for _, prefix := range podGroupExcludedPodLabelPrefixes {
		if strings.HasPrefix(labelKey, prefix) {
			return true
		}
	}
	return false
}

// parseNetworkTopologyFromPod extracts NetworkTopology configuration from Pod annotations
func parseNetworkTopologyFromPod(pod *v1.Pod) *scheduling.NetworkTopologySpec {
	annotations := pod.Annotations
	if annotations == nil {
		return nil
	}

	// Check if any NetworkTopology annotations are present
	modeStr, modeExists := annotations[topologyv1alpha1.NetworkTopologyModeAnnotationKey]
	tierStr, tierExists := annotations[topologyv1alpha1.NetworkTopologyHighestTierAnnotationKey]

	if !modeExists && !tierExists {
		return nil
	}

	nt := &scheduling.NetworkTopologySpec{
		Mode: scheduling.HardNetworkTopologyMode,
	}

	// Parse mode
	if modeExists {
		mode := scheduling.NetworkTopologyMode(strings.ToLower(modeStr))
		if mode == scheduling.HardNetworkTopologyMode || mode == scheduling.SoftNetworkTopologyMode {
			nt.Mode = mode
		} else {
			klog.Warningf("Invalid network topology mode %q in pod %s/%s, using default 'hard' mode", modeStr, pod.Namespace, pod.Name)
		}
	}

	// Parse highest tier allowed
	if tierExists {
		if tier, err := strconv.Atoi(tierStr); err == nil {
			nt.HighestTierAllowed = &tier
		} else {
			klog.Warningf("Invalid network topology highest tier %s in pod %s/%s: %v", tierStr, pod.Namespace, pod.Name, err)
		}
	}

	return nt
}

func (pg *pgcontroller) shouldUpdateExistingPodGroup(podGroup *scheduling.PodGroup, pod *v1.Pod) bool {
	isUpdated := false

	newPodGroup := pg.buildPodGroupFromPod(pod, podGroup.Name)
	if !reflect.DeepEqual(newPodGroup.Spec, podGroup.Spec) {
		podGroup.Spec = newPodGroup.Spec
		isUpdated = true
	}

	if !equalStringMap(newPodGroup.Labels, podGroup.Labels) {
		podGroup.Labels = newPodGroup.Labels
		isUpdated = true
	}

	mergedAnnotations := mergePodGroupAnnotations(podGroup.Annotations, newPodGroup.Annotations)
	if !equalStringMap(mergedAnnotations, podGroup.Annotations) {
		podGroup.Annotations = mergedAnnotations
		isUpdated = true
	}

	return isUpdated
}

// equalStringMap treats nil and empty maps as equal: the API server drops empty
// maps, so DeepEqual would otherwise report a difference on every reconcile.
func equalStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if bValue, ok := b[key]; !ok || bValue != value {
			return false
		}
	}
	return true
}

// mergePodGroupAnnotations preserves runtime annotations already attached to an
// automatic PodGroup. The controller owns only Volcano annotation domains; a
// newer value derived from the Pod or its owner wins, while an omitted value is
// retained. In particular, Repack's placement lease must survive a native
// workload's rollout until the Repack engine explicitly releases it.
func mergePodGroupAnnotations(existing, desired map[string]string) map[string]string {
	merged := make(map[string]string, len(existing)+len(desired))
	for key, value := range existing {
		merged[key] = value
	}
	for key, value := range desired {
		if isVolcanoAnnotation(key) {
			merged[key] = value
		}
	}
	return merged
}

func isVolcanoAnnotation(key string) bool {
	domain, _, found := strings.Cut(key, "/")
	return found && (domain == "volcano.sh" || strings.HasSuffix(domain, ".volcano.sh"))
}

func newPGOwnerReferences(pod *v1.Pod) []metav1.OwnerReference {
	if len(pod.OwnerReferences) != 0 {
		for _, ownerReference := range pod.OwnerReferences {
			if ownerReference.Controller != nil && *ownerReference.Controller {
				return pod.OwnerReferences
			}
		}
	}

	gvk := schema.GroupVersionKind{
		Group:   v1.SchemeGroupVersion.Group,
		Version: v1.SchemeGroupVersion.Version,
		Kind:    "Pod",
	}
	ref := metav1.NewControllerRef(pod, gvk)
	return []metav1.OwnerReference{*ref}
}
