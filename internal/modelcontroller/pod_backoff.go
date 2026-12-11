package modelcontroller

import (
	"sync"
	"time"

	"github.com/kubeai-project/kubeai/internal/k8sutils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"
)

const (
	defaultPodFailureInitialBackoff = 5 * time.Second
	defaultPodFailureMaxBackoff     = 5 * time.Minute
)

// podFailureBackoff tracks consecutive terminal pod failures per Model so the
// first failure is replaced immediately while repeated rapid failures back off
// exponentially (preventing pod churn when a node repeatedly rejects admission).
// It also records when each terminal pod was first observed so retention
// pruning preserves newly failed pods even when their status timestamps are stale.
type podFailureBackoff struct {
	mu      sync.Mutex
	clock   clock.Clock
	initial time.Duration
	max     time.Duration
	entries map[string]*modelFailureState
}

type modelFailureState struct {
	podHash            string
	seenTerminal       map[string]struct{}
	observedTerminalAt map[string]time.Time
	backoffActive      bool
	backoff            time.Duration
	backoffUntil       time.Time
	lastFailure        time.Time
}

func (s *modelFailureState) resetBackoff() {
	s.backoffActive = false
	s.backoff = 0
	s.backoffUntil = time.Time{}
}

func newPodFailureBackoff(clk clock.Clock) *podFailureBackoff {
	return &podFailureBackoff{
		clock:   clk,
		initial: defaultPodFailureInitialBackoff,
		max:     defaultPodFailureMaxBackoff,
		entries: map[string]*modelFailureState{},
	}
}

func podIdentity(p corev1.Pod) string {
	if p.UID != "" {
		return string(p.UID)
	}
	return p.Namespace + "/" + p.Name
}

// observeTerminalPods records the first-observed time for each non-terminating
// terminal pod on the Model, prunes records for pods that are no longer present,
// and returns a snapshot map of pod identity -> first-observed time.
// When no terminal pods exist, no entry is allocated and any existing entry is removed.
func (b *podFailureBackoff) observeTerminalPods(modelKey string, pods []corev1.Pod) map[string]time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()

	var terminalIDs []string
	for _, p := range pods {
		if p.DeletionTimestamp != nil || !k8sutils.PodIsTerminal(&p) {
			continue
		}
		terminalIDs = append(terminalIDs, podIdentity(p))
	}

	if len(terminalIDs) == 0 {
		delete(b.entries, modelKey)
		return nil
	}

	now := b.clock.Now()
	state, ok := b.entries[modelKey]
	if !ok {
		state = &modelFailureState{
			seenTerminal:       map[string]struct{}{},
			observedTerminalAt: map[string]time.Time{},
		}
		b.entries[modelKey] = state
	}

	nextObserved := make(map[string]time.Time, len(terminalIDs))
	snapshot := make(map[string]time.Time, len(terminalIDs))
	for _, id := range terminalIDs {
		t, exists := state.observedTerminalAt[id]
		if !exists {
			t = now
		}
		nextObserved[id] = t
		snapshot[id] = t
	}
	state.observedTerminalAt = nextObserved
	for id := range state.seenTerminal {
		if _, exists := nextObserved[id]; !exists {
			delete(state.seenTerminal, id)
		}
	}
	return snapshot
}

// evaluate updates failure tracking for modelKey and returns the remaining
// backoff duration if pod creations in plan should be deferred, or 0 if
// creations may proceed immediately.
func (b *podFailureBackoff) evaluate(modelKey string, plan *podPlan) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.clock.Now()

	// Avoid retaining or allocating backoff state when there are no terminal pods
	// for this hash (also clears backoff if an operator manually deleted them).
	if len(plan.matchingTerminalPods) == 0 {
		if state, ok := b.entries[modelKey]; ok {
			if len(state.observedTerminalAt) == 0 {
				delete(b.entries, modelKey)
			} else {
				state.podHash = plan.expectedHash
				state.resetBackoff()
				state.lastFailure = time.Time{}
			}
		}
		return 0
	}

	state, ok := b.entries[modelKey]
	if !ok {
		state = &modelFailureState{
			podHash:            plan.expectedHash,
			seenTerminal:       map[string]struct{}{},
			observedTerminalAt: map[string]time.Time{},
		}
		b.entries[modelKey] = state
	} else if state.podHash != plan.expectedHash {
		// Reset backoff on spec changes while preserving seenTerminal so retained
		// terminal pods from an earlier hash do not re-arm backoff on rollback.
		state.podHash = plan.expectedHash
		state.resetBackoff()
		state.lastFailure = time.Time{}
	}

	var newFailures int
	for _, p := range plan.matchingTerminalPods {
		id := podIdentity(p)
		if _, seen := state.seenTerminal[id]; !seen {
			state.seenTerminal[id] = struct{}{}
			newFailures++
		}
	}

	// Expire backoff state after a quiet period of 2 * max with no failures.
	if state.backoffActive && !state.lastFailure.IsZero() && now.Sub(state.lastFailure) >= 2*b.max {
		state.resetBackoff()
	}

	if newFailures > 0 && len(plan.toCreate) > 0 {
		if !state.backoffActive {
			// First failure since healthy/quiet state: replace immediately and arm
			// backoff in case the replacement also transitions to a terminal phase.
			state.backoffActive = true
			state.backoff = 0
			state.backoffUntil = time.Time{}
		} else {
			// Consecutive failure before recovery: advance exponential backoff.
			if state.backoff == 0 {
				state.backoff = b.initial
			} else {
				state.backoff = min(state.backoff*2, b.max)
			}
			state.backoffUntil = now.Add(state.backoff)
		}
		state.lastFailure = now
	}

	// Reset backoff once all desired replicas are up-to-date and Ready (even if
	// this snapshot also recorded a new terminal pod, e.g., after scaling down).
	if len(plan.toCreate) == 0 && plan.desiredReplicas > 0 && plan.readyMatching >= plan.desiredReplicas {
		state.resetBackoff()
		return 0
	}

	if len(plan.toCreate) > 0 && now.Before(state.backoffUntil) {
		return state.backoffUntil.Sub(now)
	}

	return 0
}

// forget deletes tracked state for a removed Model.
func (b *podFailureBackoff) forget(modelKey string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.entries, modelKey)
}
