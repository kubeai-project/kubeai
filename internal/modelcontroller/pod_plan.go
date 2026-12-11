package modelcontroller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	kubeaiv1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/k8sutils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// maxRetainedTerminalPods caps the number of terminal (Failed/Succeeded) Pods
	// kept per Model for post-mortem inspection; older excess Pods are pruned.
	// Retention ordering is best-effort across controller restarts when a
	// terminal Pod's status carries no termination timestamps.
	maxRetainedTerminalPods = 3
)

// calculatePodPlan calculates the Pod plan for the given Model.
// It assumes the list of Pods represents an accurate snapshot of the current state.
// It returns a Pod plan that contains Pods to create and delete.
// If a rollout is required, it will return a Pod plan that:
// - Adds a surge Pod
// - Recreates any out-of-date Pod that is not Ready immediately
// - Waits for all Pods to be Ready before recreating any out-of-date Pods that are Ready
func (r *ModelReconciler) calculatePodPlan(allPods *corev1.PodList, model *kubeaiv1.Model, modelConfig ModelConfig, observedTerminalAt map[string]time.Time) (*podPlan, error) {
	var podForModel *corev1.Pod

	switch model.Spec.Engine {
	case kubeaiv1.OLlamaEngine:
		podForModel = r.oLlamaPodForModel(model, modelConfig)
	case kubeaiv1.FasterWhisperEngine:
		podForModel = r.fasterWhisperPodForModel(model, modelConfig)
	case kubeaiv1.InfinityEngine:
		podForModel = r.infinityPodForModel(model, modelConfig)
	case kubeaiv1.SGLangEngine:
		podForModel = r.sGLangPodForModel(model, modelConfig)
	case kubeaiv1.LlamaCppEngine:
		podForModel = r.llamaCppPodForModel(model, modelConfig)
	default:
		podForModel = r.vLLMPodForModel(model, modelConfig)
	}

	if err := applyJSONPatchToPod(r.ModelServerPods.JSONPatches, podForModel); err != nil {
		return nil, err
	}

	expectedHash := k8sutils.PodHash(podForModel.Spec)
	podForModel.GenerateName = fmt.Sprintf("model-%s-%s-", model.Name, expectedHash)
	k8sutils.SetLabel(podForModel, kubeaiv1.PodHashLabel, expectedHash)

	var (
		readyAll  int
		outOfDate []corev1.Pod
		remainder = make(map[string]*corev1.Pod)
	)

	podKey := func(p corev1.Pod) string {
		return p.Namespace + "/" + p.Name
	}

	// Exclude terminating and terminal (Failed/Succeeded) pods from active replica
	// calculations (matching ReplicaSet's IsPodActive semantics).
	activePods, terminalPods := partitionPods(allPods.Items)

	sortPodsByDeletionOrder(activePods, expectedHash)

	var readyMatching int32
	for _, p := range activePods {
		remainder[podKey(p)] = &p

		upToDate := k8sutils.GetLabel(&p, kubeaiv1.PodHashLabel) == expectedHash

		if k8sutils.PodIsReady(&p) {
			readyAll++
			if upToDate {
				readyMatching++
			}
		}

		if !upToDate {
			outOfDate = append(outOfDate, p)
		}
	}

	var (
		details              []string
		toCreate             []*corev1.Pod
		toDelete             []*corev1.Pod
		scaleDownDeleted     = make(map[string]struct{})
		pairedRolloutDeletes = make(map[string]struct{})
	)
	appendToDelete := func(p corev1.Pod) {
		delete(remainder, podKey(p))
		toDelete = append(toDelete, &p)
	}

	var desiredReplicas int32
	// NOTE: Replicas could be nil if autoscaling is disabled.
	if model.Spec.Replicas != nil {
		desiredReplicas = *model.Spec.Replicas
	}
	if len(outOfDate) > 0 {
		desiredReplicas += r.ModelRollouts.Surge
	}
	observedReplicas := int32(len(activePods))
	replicaDiff := observedReplicas - desiredReplicas
	replicaDiffAbs := int32(math.Abs(float64(replicaDiff)))

	switch {
	case replicaDiff == 0:
		// At correct scale.
	case replicaDiff < 0:
		// Create Pods.
		details = append(details, fmt.Sprintf("Creating %d Pods", replicaDiffAbs))
		for i := int32(0); i < replicaDiffAbs; i++ {
			toCreate = append(toCreate, podForModel.DeepCopy())
		}
	case replicaDiff > 0:
		// Delete Pods.
		details = append(details, fmt.Sprintf("Deleting %d Pods", replicaDiffAbs))
		toDeleteCount := replicaDiffAbs
		for _, pod := range activePods {
			if toDeleteCount == 0 {
				break
			}
			scaleDownDeleted[podKey(pod)] = struct{}{}
			appendToDelete(pod)
			toDeleteCount--
		}
	}

	var recreated int
	for _, pod := range outOfDate {
		if !k8sutils.PodIsReady(&pod) {
			details = append(details, fmt.Sprintf("Out-of-date Pod %q is not ready, immediately recreating", pod.Name))
			appendToDelete(pod)
			// Avoid recreating the surge Pod when rollout is complete.
			if recreated < len(outOfDate)-int(r.ModelRollouts.Surge) {
				if _, scaledDown := scaleDownDeleted[podKey(pod)]; !scaledDown {
					pairedRolloutDeletes[podKey(pod)] = struct{}{}
				}
				toCreate = append(toCreate, podForModel.DeepCopy())
				recreated++
			}
			continue
		}
		if readyAll == int(desiredReplicas) {
			details = append(details, fmt.Sprintf("All Pods ready, recreating out-of-date Pod %q", pod.Name))
			appendToDelete(pod)
			// Avoid recreating the surge Pod when rollout is complete.
			if recreated < len(outOfDate)-int(r.ModelRollouts.Surge) {
				if _, scaledDown := scaleDownDeleted[podKey(pod)]; !scaledDown {
					pairedRolloutDeletes[podKey(pod)] = struct{}{}
				}
				toCreate = append(toCreate, podForModel.DeepCopy())
				recreated++
			}
			break
		}
	}

	toPrune, matchingTerminalPods, pruneDetails := planTerminalPods(terminalPods, expectedHash, observedTerminalAt)
	details = append(details, pruneDetails...)

	toRemain := make([]*corev1.Pod, 0, len(remainder))
	for _, pod := range remainder {
		toRemain = append(toRemain, pod)
	}

	return &podPlan{
		model:                model,
		expectedHash:         expectedHash,
		desiredReplicas:      desiredReplicas,
		readyMatching:        readyMatching,
		matchingTerminalPods: matchingTerminalPods,
		toCreate:             toCreate,
		toDelete:             toDelete,
		toPrune:              toPrune,
		toRemain:             toRemain,
		pairedRolloutDeletes: pairedRolloutDeletes,
		details:              details,
	}, nil
}

type podPlan struct {
	model                *kubeaiv1.Model
	expectedHash         string
	desiredReplicas      int32
	readyMatching        int32
	matchingTerminalPods []corev1.Pod
	toCreate             []*corev1.Pod
	toDelete             []*corev1.Pod
	toPrune              []*corev1.Pod
	toRemain             []*corev1.Pod
	pairedRolloutDeletes map[string]struct{}
	details              []string
}

func (pp *podPlan) containsActions() bool {
	return len(pp.toCreate) > 0 || len(pp.toDelete) > 0
}

// deferCreations suppresses planned pod creations during failure backoff and
// also defers any rollout deletions paired with those creations so serving
// replicas are not deleted without a replacement.
func (pp *podPlan) deferCreations(requeueAfter time.Duration) {
	pp.toCreate = nil
	if len(pp.pairedRolloutDeletes) > 0 {
		kept := pp.toDelete[:0]
		for _, pod := range pp.toDelete {
			key := pod.Namespace + "/" + pod.Name
			if _, paired := pp.pairedRolloutDeletes[key]; paired {
				pp.toRemain = append(pp.toRemain, pod)
				continue
			}
			kept = append(kept, pod)
		}
		pp.toDelete = kept
		clear(pp.pairedRolloutDeletes)
	}
	pp.details = append(pp.details, fmt.Sprintf("Deferring pod creation for %s due to consecutive failures", requeueAfter))
}

// execute returns true if a Pod was created or deleted.
func (pp *podPlan) execute(ctx context.Context, client client.Client, scheme *runtime.Scheme) (bool, error) {
	log := log.FromContext(ctx)

	detailsCSV := strings.Join(pp.details, ", ")
	log.Info("Executing Pod plan", "modelName", pp.model.Name, "details", detailsCSV)

	var changed bool

	// Delete before create to avoid unnecessary Node scale-ups.
	for _, pod := range pp.toDelete {
		if err := client.Delete(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: pod.Namespace,
				Name:      pod.Name,
			},
		}); err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("Pod already deleted", "podName", pod.Name)
			} else {
				return changed, fmt.Errorf("deleting pod: %w", err)
			}
		}
		changed = true
	}

	for _, pod := range pp.toCreate {
		if err := ctrl.SetControllerReference(pp.model, pod, scheme); err != nil {
			return changed, fmt.Errorf("setting controller reference: %w", err)
		}
		if err := client.Create(ctx, pod, k8sutils.DefaultCreateOptions()); err != nil {
			if apierrors.IsAlreadyExists(err) {
				log.Info("Pod already exists", "podName", pod.Name)
			} else {
				return changed, fmt.Errorf("creating pod: %w", err)
			}
		}
		changed = true
	}

	return changed, nil
}

// prune deletes excess terminal pods beyond maxRetainedTerminalPods. It is
// called after execute and adapter reconciliation so a pruning error never
// blocks recovery, while returning any errors so the controller retries.
func (pp *podPlan) prune(ctx context.Context, k8sClient client.Client) (bool, error) {
	log := log.FromContext(ctx)

	var (
		pruned   bool
		pruneErr error
	)
	for _, pod := range pp.toPrune {
		log.Info("Pruning excess terminal Pod", "modelName", pp.model.Name, "podName", pod.Name)
		var deleteOpts []client.DeleteOption
		if pod.UID != "" {
			uid := pod.UID
			deleteOpts = append(deleteOpts, client.Preconditions{UID: &uid})
		}
		if err := k8sClient.Delete(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: pod.Namespace,
				Name:      pod.Name,
			},
		}, deleteOpts...); err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("Terminal pod already deleted", "podName", pod.Name)
			} else {
				pruneErr = errors.Join(pruneErr, fmt.Errorf("pruning terminal pod %q: %w", pod.Name, err))
			}
			continue
		}
		pruned = true
	}

	return pruned, pruneErr
}

// partitionPods splits non-terminating pods into active and terminal slices.
func partitionPods(pods []corev1.Pod) (activePods, terminalPods []corev1.Pod) {
	for _, p := range pods {
		if p.DeletionTimestamp != nil {
			continue
		}
		if k8sutils.PodIsTerminal(&p) {
			terminalPods = append(terminalPods, p)
			continue
		}
		activePods = append(activePods, p)
	}
	return activePods, terminalPods
}

// planTerminalPods selects excess terminal pods beyond maxRetainedTerminalPods
// for pruning (oldest effective termination time first) and returns all
// terminal pods matching expectedHash.
func planTerminalPods(terminalPods []corev1.Pod, expectedHash string, observedTerminalAt map[string]time.Time) (toPrune []*corev1.Pod, matching []corev1.Pod, details []string) {
	if len(terminalPods) > maxRetainedTerminalPods {
		sort.SliceStable(terminalPods, func(i, j int) bool {
			ti := podTerminationTime(&terminalPods[i])
			tj := podTerminationTime(&terminalPods[j])
			ei := effectiveTerminationTime(ti, observedTerminalAt[podIdentity(terminalPods[i])])
			ej := effectiveTerminationTime(tj, observedTerminalAt[podIdentity(terminalPods[j])])
			if !ei.Equal(ej) {
				return ei.Before(ej)
			}
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			ci := terminalPods[i].CreationTimestamp.Time
			cj := terminalPods[j].CreationTimestamp.Time
			if !ci.Equal(cj) {
				return ci.Before(cj)
			}
			return terminalPods[i].Name < terminalPods[j].Name
		})
		excess := len(terminalPods) - maxRetainedTerminalPods
		toPrune = make([]*corev1.Pod, 0, excess)
		details = make([]string, 0, excess)
		for i := 0; i < excess; i++ {
			pod := terminalPods[i]
			details = append(details, fmt.Sprintf("Pruning excess terminal Pod %q", pod.Name))
			toPrune = append(toPrune, &pod)
		}
	}

	for _, p := range terminalPods {
		if k8sutils.GetLabel(&p, kubeaiv1.PodHashLabel) == expectedHash {
			matching = append(matching, p)
		}
	}

	return toPrune, matching, details
}

func effectiveTerminationTime(podTime, observedAt time.Time) time.Time {
	if observedAt.After(podTime) {
		return observedAt
	}
	return podTime
}

// podTerminationTime returns the latest observed lifecycle timestamp on a
// terminal Pod so retention keeps the most recently failed Pods even when a
// long-running replica had an older CreationTimestamp than previously failed Pods.
func podTerminationTime(p *corev1.Pod) time.Time {
	latest := p.CreationTimestamp.Time
	update := func(t time.Time) {
		if t.After(latest) {
			latest = t
		}
	}
	if p.Status.StartTime != nil {
		update(p.Status.StartTime.Time)
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if cs.State.Terminated != nil {
			update(cs.State.Terminated.FinishedAt.Time)
		}
		if cs.LastTerminationState.Terminated != nil {
			update(cs.LastTerminationState.Terminated.FinishedAt.Time)
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Terminated != nil {
			update(cs.State.Terminated.FinishedAt.Time)
		}
		if cs.LastTerminationState.Terminated != nil {
			update(cs.LastTerminationState.Terminated.FinishedAt.Time)
		}
	}
	for _, cond := range p.Status.Conditions {
		update(cond.LastTransitionTime.Time)
	}
	return latest
}

// sortPodsByDeletionOrder ensures Pods that are to be deleted/recreated
// first are lower index.
func sortPodsByDeletionOrder(pods []corev1.Pod, expectedHash string) {
	sort.SliceStable(pods, func(i, j int) bool {
		// Not ready Pods should be deleted first.
		iReady := k8sutils.PodIsReady(&pods[i])
		jReady := k8sutils.PodIsReady(&pods[j])
		if iReady != jReady {
			return !iReady
		}

		// Unscheduled Pods should be deleted first.
		iScheduled := k8sutils.PodIsScheduled(&pods[i])
		jScheduled := k8sutils.PodIsScheduled(&pods[j])
		if iScheduled != jScheduled {
			return !iScheduled
		}

		// Delete Pods that are from older hash first
		iHash := k8sutils.GetLabel(&pods[i], kubeaiv1.PodHashLabel)
		jHash := k8sutils.GetLabel(&pods[j], kubeaiv1.PodHashLabel)
		if iHash != jHash {
			return iHash != expectedHash
		}

		// Younger Pods should be deleted first.
		iCreationTime := pods[i].CreationTimestamp.Time
		jCreationTime := pods[j].CreationTimestamp.Time
		return iCreationTime.After(jCreationTime)
	})
}
