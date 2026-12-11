package modelcontroller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
)

func failedTestPod(name string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID("uid-" + name),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
		},
	}
}

func makeTestPlan(hash string, desired, readyMatching int32, createCount int, terminal ...corev1.Pod) *podPlan {
	toCreate := make([]*corev1.Pod, createCount)
	for i := range toCreate {
		toCreate[i] = &corev1.Pod{}
	}
	return &podPlan{
		expectedHash:         hash,
		desiredReplicas:      desired,
		readyMatching:        readyMatching,
		matchingTerminalPods: terminal,
		toCreate:             toCreate,
	}
}

func TestPodFailureBackoff_ExponentialAndCap(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))
	b := newPodFailureBackoff(5*time.Second, 5*time.Minute, clk)
	const key = "default/m1"
	const hash = "hash-1"

	// First failure: replace immediately (0 delay).
	p1 := failedTestPod("p1")
	require.Zero(t, b.evaluate(key, makeTestPlan(hash, 1, 0, 1, p1)))

	// Replacement stays Pending (no creations needed) -> still 0 delay.
	clk.Step(2 * time.Second)
	require.Zero(t, b.evaluate(key, makeTestPlan(hash, 1, 0, 0, p1)))

	// Consecutive failures: 5s -> 10s -> 20s -> 40s -> 80s -> 160s -> 300s -> 300s.
	expectedDelays := []time.Duration{
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		160 * time.Second,
		5 * time.Minute,
		5 * time.Minute,
	}

	retained := []corev1.Pod{p1}
	for i, want := range expectedDelays {
		next := failedTestPod(fmt.Sprintf("p%d", i+2))
		retained = append(retained, next)
		if len(retained) > maxRetainedTerminalPods {
			retained = retained[len(retained)-maxRetainedTerminalPods:]
		}

		// New failure triggers expected backoff.
		got := b.evaluate(key, makeTestPlan(hash, 1, 0, 1, retained...))
		require.Equal(t, want, got, "step %d", i)

		// Stray reconcile mid-backoff returns remaining time without advancing backoff.
		clk.Step(2 * time.Second)
		gotMid := b.evaluate(key, makeTestPlan(hash, 1, 0, 1, retained...))
		require.Equal(t, want-2*time.Second, gotMid, "mid-backoff step %d", i)

		// Once remaining duration elapses, creation is allowed.
		clk.Step(want - 2*time.Second)
		require.Zero(t, b.evaluate(key, makeTestPlan(hash, 1, 0, 1, retained...)), "after backoff step %d", i)
	}
}

func TestPodFailureBackoff_ResetsOnRecoveryHashChangeAndManualDelete(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))
	b := newPodFailureBackoff(5*time.Second, 5*time.Minute, clk)
	const key = "default/m1"

	// Trigger backoff (1st immediate, 2nd -> 5s).
	p1 := failedTestPod("p1")
	p2 := failedTestPod("p2")
	require.Zero(t, b.evaluate(key, makeTestPlan("hash-1", 1, 0, 1, p1)))
	require.Equal(t, 5*time.Second, b.evaluate(key, makeTestPlan("hash-1", 1, 0, 1, p1, p2)))

	// 1. Recovery (desired replica becomes Ready) resets backoff; subsequent scale-up and
	//    next failure both happen immediately.
	clk.Step(5 * time.Second)
	require.Zero(t, b.evaluate(key, makeTestPlan("hash-1", 1, 1, 0, p1, p2)))
	// Scale-up 1 -> 2 with retained failed pods still present: immediate.
	require.Zero(t, b.evaluate(key, makeTestPlan("hash-1", 2, 1, 1, p1, p2)))
	// Next single failure after recovery: immediate again.
	p3 := failedTestPod("p3")
	require.Zero(t, b.evaluate(key, makeTestPlan("hash-1", 1, 0, 1, p1, p2, p3)))

	// Arm backoff again (5s).
	p4 := failedTestPod("p4")
	require.Equal(t, 5*time.Second, b.evaluate(key, makeTestPlan("hash-1", 1, 0, 1, p2, p3, p4)))

	// 2. Spec hash change resets backoff immediately.
	require.Zero(t, b.evaluate(key, makeTestPlan("hash-2", 1, 0, 1)))

	// Arm backoff on hash-2.
	p5 := failedTestPod("p5")
	p6 := failedTestPod("p6")
	require.Zero(t, b.evaluate(key, makeTestPlan("hash-2", 1, 0, 1, p5)))
	require.Equal(t, 5*time.Second, b.evaluate(key, makeTestPlan("hash-2", 1, 0, 1, p5, p6)))

	// 3. Manual deletion of all terminal pods clears backoff and removes entry.
	require.Zero(t, b.evaluate(key, makeTestPlan("hash-2", 1, 0, 1)))
	require.NotContains(t, b.entries, key)

	// Healthy models with no terminal pods never allocate backoff entries.
	require.Zero(t, b.evaluate("default/healthy-model", makeTestPlan("hash-1", 1, 1, 0)))
	require.NotContains(t, b.entries, "default/healthy-model")
}

func TestPodFailureBackoff_PartialReadinessDoesNotReset(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))
	b := newPodFailureBackoff(5*time.Second, 5*time.Minute, clk)
	const key = "default/m-multi"
	const hash = "hash-1"

	// 3 desired replicas, 2 Ready, 3rd keeps failing.
	p1 := failedTestPod("p1")
	require.Zero(t, b.evaluate(key, makeTestPlan(hash, 3, 2, 1, p1)))

	// Intermediate reconcile while replacement is Pending (2/3 ready) must not reset backoff.
	require.Zero(t, b.evaluate(key, makeTestPlan(hash, 3, 2, 0, p1)))

	// Replacement fails -> should back off 5s.
	p2 := failedTestPod("p2")
	require.Equal(t, 5*time.Second, b.evaluate(key, makeTestPlan(hash, 3, 2, 1, p1, p2)))
}

func TestPodFailureBackoff_QuietPeriodExpiry(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))
	b := newPodFailureBackoff(5*time.Second, 5*time.Minute, clk)
	const key = "default/m-expire"
	const hash = "hash-1"

	p1 := failedTestPod("p1")
	p2 := failedTestPod("p2")
	require.Zero(t, b.evaluate(key, makeTestPlan(hash, 1, 0, 1, p1)))
	require.Equal(t, 5*time.Second, b.evaluate(key, makeTestPlan(hash, 1, 0, 1, p1, p2)))

	// After 2*max (10m) quiet period, backoff expires so next failure is immediate again.
	clk.Step(10 * time.Minute)
	p3 := failedTestPod("p3")
	require.Zero(t, b.evaluate(key, makeTestPlan(hash, 1, 0, 1, p1, p2, p3)))

	// forget deletes the model's tracked entry.
	b.forget(key)
	require.NotContains(t, b.entries, key)
}
