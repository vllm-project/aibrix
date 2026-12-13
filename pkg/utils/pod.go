/*
Copyright 2024 The Aibrix Team.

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

package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"github.com/vllm-project/aibrix/pkg/constants"
	"k8s.io/klog/v2"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	NAMESPACE            = "aibrix-system"
	modelPortIdentifier  = constants.ModelLabelPort
	defaultPodMetricPort = 8000
)

var (
	ReplicaSetDeploymentFinder = regexp.MustCompile(`^(.*)-\w+$`)     // Deployment-[random name]
	RayClusterFleetFinder      = regexp.MustCompile(`^(.*)-\w+-\w+$`) // RayClusterFleet-[random name]-[random name]
)

var DeploymentIdentifier string = getDeploymentIdentifier()

func getDeploymentIdentifier() string {
	return LoadEnv("AIBRIX_POD_DEPLOYMENT_LABEL", "app.kubernetes.io/name")
}

// GeneratePodKey generates a key in the format "namespace/name" for a given pod.
// It concatenates rather than using fmt because routers call it for every
// candidate pod on the request path.
func GeneratePodKey(podNamespace, podName string) string {
	return podNamespace + "/" + podName
}

// ParsePodKey parses a key in the format "namespace/podName".
// Returns (namespace, podName, success).
func ParsePodKey(key string) (string, string, bool) {
	parts := strings.Split(key, "/")
	if len(parts) != 2 {
		klog.V(4).Infof("Invalid key format: %q. Expected format: namespace/name", key)
		return "", "", false
	}
	return parts[0], parts[1], true
}

func IsPodActive(p *v1.Pod) bool {
	return v1.PodSucceeded != p.Status.Phase &&
		v1.PodFailed != p.Status.Phase &&
		p.DeletionTimestamp == nil
}

// IsPodTerminating check if pod is in terminating status via whether the deletion timestamp is set
func IsPodTerminating(p *v1.Pod) bool {
	return !IsPodTerminal(p) &&
		p.DeletionTimestamp != nil
}

func IsPodDraining(p *v1.Pod) bool {
	return p != nil && p.Annotations[constants.PodDrainingAnnotationKey] == "true"
}

// In order to avoid introduce k8s.io/kubernetes package, some helpers code are replicated here.
// source code: https://github.com/kubernetes/kubernetes/blob/master/pkg/api/v1/pod/util.go

// IsPodReady returns true if a pod is ready; false otherwise.
func IsPodReady(pod *v1.Pod) bool {
	return IsPodReadyConditionTrue(pod.Status)
}

// IsPodTerminal returns true if a pod is terminal, all containers are stopped and cannot ever regress.
func IsPodTerminal(pod *v1.Pod) bool {
	return IsPodPhaseTerminal(pod.Status.Phase)
}

// IsPodPhaseTerminal returns true if the pod's phase is terminal.
func IsPodPhaseTerminal(phase v1.PodPhase) bool {
	return phase == v1.PodFailed || phase == v1.PodSucceeded
}

// IsPodReadyConditionTrue returns true if a pod is ready; false otherwise.
func IsPodReadyConditionTrue(status v1.PodStatus) bool {
	condition := GetPodReadyCondition(status)
	return condition != nil && condition.Status == v1.ConditionTrue
}

// GetPodReadyCondition extracts the pod ready condition from the given status and returns that.
// Returns nil if the condition is not present.
func GetPodReadyCondition(status v1.PodStatus) *v1.PodCondition {
	_, condition := GetPodCondition(&status, v1.PodReady)
	return condition
}

// GetPodCondition extracts the provided condition from the given status and returns that.
// Returns nil and -1 if the condition is not present, and the index of the located condition.
func GetPodCondition(status *v1.PodStatus, conditionType v1.PodConditionType) (int, *v1.PodCondition) {
	if status == nil {
		return -1, nil
	}
	return GetPodConditionFromList(status.Conditions, conditionType)
}

// GetPodConditionFromList extracts the provided condition from the given list of condition and
// returns the index of the condition and the condition. Returns -1 and nil if the condition is not present.
func GetPodConditionFromList(conditions []v1.PodCondition, conditionType v1.PodConditionType) (int, *v1.PodCondition) {
	if conditions == nil {
		return -1, nil
	}
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return i, &conditions[i]
		}
	}
	return -1, nil
}

// SetConditionInList sets the specific condition type on the given PodAutoscaler to the specified value with the given
// reason and message.
// The message and args are treated like a format string.
// The condition will be added if it is not present. The new list will be returned.
func SetConditionInList(inputList []metav1.Condition, conditionType string, status metav1.ConditionStatus, reason, message string, args ...interface{}) []metav1.Condition {
	resList := inputList
	var existingCond *metav1.Condition
	for i, condition := range resList {
		if condition.Type == conditionType {
			// can't take a pointer to an iteration variable
			existingCond = &resList[i]
			break
		}
	}

	if existingCond == nil {
		resList = append(resList, metav1.Condition{
			Type: conditionType,
		})
		existingCond = &resList[len(resList)-1]
	}

	if existingCond.Status != status {
		existingCond.LastTransitionTime = metav1.Now()
	}

	existingCond.Status = status
	existingCond.Reason = reason
	existingCond.Message = fmt.Sprintf(message, args...)

	return resList
}

func GetPodListByLabelSelector(ctx context.Context, podLister client.Client, namespace string, selector labels.Selector) (*v1.PodList, error) {
	podList := &v1.PodList{}
	err := podLister.List(ctx, podList, &client.ListOptions{
		Namespace:     namespace,
		LabelSelector: selector,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to get pods: %v", err)
	}
	return podList, nil
}

func CountReadyPods(podList *v1.PodList) (int64, error) {
	if podList == nil || len(podList.Items) == 0 {
		return 0, nil
	}

	readyPodCount := 0
	for _, pod := range podList.Items {
		isReady := IsPodReady(&pod)
		if pod.Status.Phase == v1.PodRunning && isReady {
			readyPodCount++
		}
		klog.V(4).InfoS("CountReadyPods Pod status", "name", pod.Name, "phase", pod.Status.Phase, "ready", isReady)
	}

	return int64(readyPodCount), nil
}

func FilterReadyPod(pod *v1.Pod) bool {
	return pod.Status.PodIP != "" && !IsPodTerminating(pod) && !IsPodDraining(pod) && IsPodReady(pod) && HasRoutableEndpoint(pod)
}

// CountRoutablePods filters and returns the number of pods that are routable.
// A pod is routable if it have a valid PodIP and not in terminating state.
func CountRoutablePods(pods []*v1.Pod) (cnt int) {
	for _, pod := range pods {
		if !FilterReadyPod(pod) {
			continue
		}
		cnt++
	}
	return
}

// FilterRoutablePods filters and returns a list of pods that are routable.
// A pod is routable if it have a valid PodIP and not in terminating state.
func FilterRoutablePods(pods []*v1.Pod) []*v1.Pod {
	readyPods := make([]*v1.Pod, 0, len(pods))
	for _, pod := range pods {
		if !FilterReadyPod(pod) {
			continue
		}
		readyPods = append(readyPods, pod)
	}
	return readyPods
}

// FilterRoutablePodsInPlace filters a list of pods that are routable.
// A pod is routable if it have a valid PodIP and not in terminating state.
func FilterRoutablePodsInPlace(pods []*v1.Pod) []*v1.Pod {
	readyCnt := 0
	for i, pod := range pods {
		if !FilterReadyPod(pod) {
			continue
		} else if readyCnt != i {
			pods[readyCnt] = pod
		}
		readyCnt++
	}
	return pods[:readyCnt]
}

// FilterActivePods returns active pods.
func FilterActivePods(pods []v1.Pod) []v1.Pod {
	return FilterPods(pods, FilterReadyPod)
}

type filterPod func(p *v1.Pod) bool

// FilterPods returns replica sets that are filtered by filterFn (all returned ones should match filterFn).
func FilterPods(pods []v1.Pod, filterFn filterPod) []v1.Pod {
	var filtered []v1.Pod
	for i := range pods {
		if filterFn(&pods[i]) {
			filtered = append(filtered, pods[i])
		}
	}
	return filtered
}

// FilterPodsByLabel filters pods that have a specific label key-value pair
func FilterPodsByLabel(pods []*v1.Pod, labelKey, labelValue string) []*v1.Pod {
	var filtered []*v1.Pod
	for _, pod := range pods {
		if value, exists := pod.Labels[labelKey]; exists && value == labelValue {
			filtered = append(filtered, pod)
		}
	}
	return filtered
}

// FilterPodsByLabelSelector filter pod by k8s labelSelector
func FilterPodsByLabelSelector(pods []*v1.Pod, labelSelector string) ([]*v1.Pod, error) {
	// k8s labelSelector format, eg: "k=v"、"env in (prod,stg)"
	if labelSelector == "" {
		return pods, nil
	}
	sel, err := labels.Parse(labelSelector)
	if err != nil {
		return nil, err
	}
	out := make([]*v1.Pod, 0, len(pods))
	for _, p := range pods {
		klog.V(3).InfoS("filtering pod", "pod", p.Name)
		if sel.Matches(labels.Set(p.Labels)) {
			out = append(out, p)
			klog.V(3).InfoS("filter passed", "pod", p.Name)
		}
	}
	return out, nil
}

// DeploymentNameFromPod extracts the deployment name from the pod using two methods:
// 1. If the pod has a label with the key "app.kubernetes.io/name", its value is considered the deployment name.
// 2. If the pod has an owner reference of kind "ReplicaSet", the deployment name is extracted from the owner reference's name.
// Alternatively, if the pod is a ray cluster node, we check:
// 1. If the pod has a label with the key "orchestration.aibrix.ai/raycluster-fleet-name", its value is considered the deployment name.
// 2. "app.kubernetes.io/name" is discared for ray cluster node identifid by the label "ray.io/is-ray-node"
// 3. If the pod has an owner reference of kind "RayCluster", the deployment name is extracted from the owner reference's name.
func DeploymentNameFromPod(pod *v1.Pod) string {
	if fleet, ok := pod.Labels[ReyClusterFleetIdentifier]; ok {
		return fleet
	} else if dpName, ok := pod.Labels[DeploymentIdentifier]; ok {
		// double check if RayClusterNodeType is not available
		isRayNode, rayOK := pod.Labels[RayClusterIdentifier]
		if !rayOK || isRayNode != RayClusterIdentifierYes {
			return dpName
		}
	}

	// Try load from ReplicaSet
	ownerReferences := pod.OwnerReferences
	if len(ownerReferences) > 0 {
		for _, ownerRef := range ownerReferences {
			var re *regexp.Regexp
			switch ownerRef.Kind {
			case "ReplicaSet":
				re = ReplicaSetDeploymentFinder
			case "RayCluster":
				re = RayClusterFleetFinder
			default:
				continue
			}

			matches := re.FindStringSubmatch(ownerRef.Name)
			if len(matches) > 1 {
				return matches[1]
			}
		}
	}

	return ""
}

// SelectRandomPod selects a random pod from the provided list, ensuring it's routable.
// It returns an error if no ready pods are available.
func SelectRandomPod(pods []*v1.Pod, randomFn func(int) int) (*v1.Pod, error) {
	readyPods := FilterRoutablePods(pods)
	if len(readyPods) == 0 {
		return nil, fmt.Errorf("no ready pods available for random selection")
	}
	randomPod := readyPods[randomFn(len(readyPods))]
	return randomPod, nil
}

func GetModelPortForPod(requestID string, pod *v1.Pod) int64 {
	value, ok := pod.Labels[modelPortIdentifier]
	if !ok {
		klog.Warningf("requestID: %v, pod: %v is missing port identifier label: %v, hence default to port: %v",
			requestID, pod.Name, modelPortIdentifier, defaultPodMetricPort)
		// if pod.Labels == nil {
		// 	pod.Labels = make(map[string]string)
		// }
		// pod.Labels[modelPortIdentifier] = strconv.Itoa(defaultPodMetricPort)
		return defaultPodMetricPort
	}

	modelPort, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		klog.Warningf("requestID: %v, pod: %v has incorrect value: %v for port identifier label: %v, hence default to port: %v",
			requestID, pod.Name, value, modelPortIdentifier, defaultPodMetricPort)
		modelPort = defaultPodMetricPort
	}
	return modelPort
}

const (
	neocloudEndpointsAnnotation = "cloud.aibrix.ai/endpoints"
	neocloudProviderAnnotation  = "cloud.aibrix.ai/provider"
)

type neocloudEndpoint struct {
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol"`
	Host          string `json:"host"`
	Port          int    `json:"port"`
}

func isNeocloudPod(pod *v1.Pod) bool {
	return pod != nil && strings.TrimSpace(pod.Annotations[neocloudProviderAnnotation]) != ""
}

func parseNeocloudEndpoints(pod *v1.Pod) []neocloudEndpoint {
	if pod == nil {
		return nil
	}
	raw := strings.TrimSpace(pod.Annotations[neocloudEndpointsAnnotation])
	if raw == "" {
		return nil
	}
	var endpoints []neocloudEndpoint
	if err := json.Unmarshal([]byte(raw), &endpoints); err != nil {
		return nil
	}
	return endpoints
}

// HasRoutableEndpoint reports whether pod has a directly dialable endpoint.
// Standard Kubernetes Pods are always routable once PodIP is assigned;
// neocloud-node Pods (annotated/labeled with cloud.aibrix.ai/provider) require
// a published TCP mapping in cloud.aibrix.ai/endpoints matching either an
// active ModelClaim route port or the Pod's model port (default 8000).
func HasRoutableEndpoint(pod *v1.Pod) bool {
	if !isNeocloudPod(pod) {
		return true
	}
	endpoints := parseNeocloudEndpoints(pod)
	if len(endpoints) == 0 {
		return false
	}
	mappedPorts := make(map[int64]struct{}, len(endpoints))
	for _, ep := range endpoints {
		proto := strings.ToUpper(strings.TrimSpace(ep.Protocol))
		if proto != "" && proto != "TCP" {
			continue
		}
		if strings.TrimSpace(ep.Host) == "" || ep.Port <= 0 || ep.Port > 65535 {
			continue
		}
		if ep.ContainerPort > 0 && ep.ContainerPort <= 65535 {
			mappedPorts[int64(ep.ContainerPort)] = struct{}{}
		}
	}
	if len(mappedPorts) == 0 {
		return false
	}

	// If the Pod carries any active ModelClaim route annotations, accept if at
	// least one claimed route port has a published TCP mapping.
	hasClaimRoutes := false
	for key, value := range pod.Annotations {
		if !strings.HasPrefix(key, constants.ModelClaimPodAnnotationPrefix) {
			continue
		}
		var entry ModelClaimRoute
		if err := json.Unmarshal([]byte(value), &entry); err == nil && entry.Port > 0 {
			hasClaimRoutes = true
			if _, ok := mappedPorts[int64(entry.Port)]; ok {
				return true
			}
		}
	}
	if hasClaimRoutes {
		return false
	}

	// Standard serving Pod: require a mapping for model.aibrix.ai/port (or default 8000).
	wantPort := int64(defaultPodMetricPort)
	if rawPort, ok := pod.Labels[modelPortIdentifier]; ok {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(rawPort), 10, 32); err == nil && parsed > 0 && parsed <= 65535 {
			wantPort = parsed
		}
	}
	_, ok := mappedPorts[wantPort]
	return ok
}

// ResolvePodEndpoint returns the host:port for containerPort on pod.
// When pod carries the neocloud-node cloud.aibrix.ai/endpoints annotation with
// a valid TCP mapping for containerPort, the remapped public host:port is
// returned; otherwise it falls back to pod.Status.PodIP:containerPort.
func ResolvePodEndpoint(pod *v1.Pod, containerPort int64) string {
	if pod != nil && containerPort > 0 && containerPort <= 65535 {
		for _, ep := range parseNeocloudEndpoints(pod) {
			proto := strings.ToUpper(strings.TrimSpace(ep.Protocol))
			if proto != "" && proto != "TCP" {
				continue
			}
			host := strings.TrimSpace(ep.Host)
			if int64(ep.ContainerPort) == containerPort && host != "" && ep.Port > 0 && ep.Port <= 65535 {
				return net.JoinHostPort(host, strconv.Itoa(ep.Port))
			}
		}
	}
	if pod == nil {
		return fmt.Sprintf(":%v", containerPort)
	}
	return net.JoinHostPort(pod.Status.PodIP, strconv.FormatInt(containerPort, 10))
}

// ModelClaimRoute is the value of a warm pod's annotation for one claim, as
// the controller writes it and the gateway reads it.
type ModelClaimRoute struct {
	Model         string `json:"model"`
	Port          int    `json:"port"`
	State         string `json:"state,omitempty"`
	WakeByRequest bool   `json:"wakeByRequest,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// ModelClaimBinding is the runtime-observed route state carried by one warm
// pod annotation. Port 0 is known but non-routable.
type ModelClaimBinding struct {
	Model string
	Port  int
	State string
	// Claim is the ModelClaim the binding belongs to, named by the
	// annotation key.
	Claim string
	// WakeByRequest says that the controller wakes this engine when asked.
	// A request for it while it sleeps is then written on the pod as a wake
	// request, rather than sent to the runtime. An older controller does not
	// set it, and wakes nothing itself.
	WakeByRequest bool
	// Reason says more than State about why the model is not served, such as
	// WaitingForRoom while a wake waits for room, or Moving while the claim
	// moves to another pod. It is empty when the state says it all.
	Reason string
}

// ModelClaimBindingsFromPod parses route.claim.model.aibrix.ai/* annotations
// on a warm runtime pod. State is additive: legacy annotations infer active
// from a positive port and activating from port 0.
func ModelClaimBindingsFromPod(pod *v1.Pod) map[string]ModelClaimBinding {
	if pod == nil || len(pod.Annotations) == 0 {
		return nil
	}
	var out map[string]ModelClaimBinding
	for key, value := range pod.Annotations {
		if !strings.HasPrefix(key, constants.ModelClaimPodAnnotationPrefix) {
			continue
		}
		var entry ModelClaimRoute
		if err := json.Unmarshal([]byte(value), &entry); err != nil || entry.Model == "" ||
			entry.Port < 0 || entry.Port > 65535 {
			klog.Warningf("pod %s has malformed ModelClaim annotation %q=%q", pod.Name, key, value)
			continue
		}
		if entry.State == "" {
			entry.State = constants.ModelClaimRoutingStateActive
			if entry.Port == 0 {
				entry.State = constants.ModelClaimRoutingStateActivating
			}
		}
		if !validModelClaimRoutingState(entry.State) {
			klog.Warningf("pod %s has invalid ModelClaim routing state in annotation %q=%q", pod.Name, key, value)
			continue
		}
		if (entry.State == constants.ModelClaimRoutingStateActive) != (entry.Port > 0) {
			klog.Warningf("pod %s has inconsistent ModelClaim routing state in annotation %q=%q", pod.Name, key, value)
			continue
		}
		if out == nil {
			out = make(map[string]ModelClaimBinding)
		}
		out[entry.Model] = ModelClaimBinding{
			Model:         entry.Model,
			Port:          entry.Port,
			State:         entry.State,
			Claim:         strings.TrimPrefix(key, constants.ModelClaimPodAnnotationPrefix),
			WakeByRequest: entry.WakeByRequest,
			Reason:        entry.Reason,
		}
	}
	return out
}

func validModelClaimRoutingState(state string) bool {
	switch state {
	case constants.ModelClaimRoutingStateActive,
		constants.ModelClaimRoutingStateActivating,
		constants.ModelClaimRoutingStateSleeping,
		constants.ModelClaimRoutingStateFailed:
		return true
	default:
		return false
	}
}

// ModelClaimsFromPod is the routing compatibility view of ModelClaim bindings.
func ModelClaimsFromPod(pod *v1.Pod) map[string]int {
	bindings := ModelClaimBindingsFromPod(pod)
	if len(bindings) == 0 {
		return nil
	}
	out := make(map[string]int, len(bindings))
	for model, binding := range bindings {
		out[model] = binding.Port
	}
	return out
}

// ModelClaimPortForPod returns the serving port for a specific served model on
// a warm runtime pod. It is called on the routing hot path, so it avoids the
// map allocation of ModelClaimsFromPod: it pre-filters annotation values with a
// cheap substring check and only unmarshals the matching claim.
func ModelClaimPortForPod(pod *v1.Pod, modelName string) (int, bool) {
	if pod == nil || len(pod.Annotations) == 0 {
		return 0, false
	}
	for key, value := range pod.Annotations {
		if !strings.HasPrefix(key, constants.ModelClaimPodAnnotationPrefix) {
			continue
		}
		if !strings.Contains(value, modelName) {
			continue
		}
		var entry struct {
			Model string `json:"model"`
			Port  int    `json:"port"`
		}
		if err := json.Unmarshal([]byte(value), &entry); err == nil && entry.Model == modelName {
			return entry.Port, true
		}
	}
	return 0, false
}

func GetPodEnv(pod *v1.Pod, envName, defaultValue string) string {
	for _, container := range pod.Spec.Containers {
		for _, env := range container.Env {
			if env.Name == envName {
				return env.Value
			}
		}
	}
	return defaultValue
}
