package loadbalancer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/apiutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/util/rand"
)

func TestConcurrentAccess(t *testing.T) {
	const (
		myModel = "myModel"
		myAddr  = "10.0.0.1:8000"
	)

	testCases := map[string]struct {
		readerCount int
		writerCount int
	}{
		"one reader_one_writer": {readerCount: 1, writerCount: 1},
		"lot of reader":         {readerCount: 1_000, writerCount: 1},
		"lot of writer":         {readerCount: 1, writerCount: 1_000},
		"lot of both":           {readerCount: 1_000, writerCount: 1_000},
	}
	for name, spec := range testCases {
		randomReadFn := []func(g *group){
			func(g *group) {
				ip, f, err := g.getBestAddr(context.Background(), &apiutils.Request{
					Model: myModel,
					LoadBalancing: v1.LoadBalancing{
						Strategy: v1.LeastLoadStrategy,
					},
				}, false)
				require.NoError(t, err)
				defer f()
				assert.Equal(t, myAddr, ip)
			},
			func(g *group) { g.getAllAddrs() },
		}
		t.Run(name, func(t *testing.T) {
			// setup endpoint with one endpoint so that requests are not waiting
			group := newEndpointGroup(v1.LoadBalancing{PrefixHash: v1.PrefixHash{Replication: 100}})
			group.reconcileEndpoints(
				map[string]endpoint{myModel: {address: myAddr}},
			)

			var startWg, doneWg sync.WaitGroup
			startWg.Add(spec.readerCount + spec.writerCount)
			doneWg.Add(spec.readerCount + spec.writerCount)
			startTogether := func(n int, f func()) {
				for i := 0; i < n; i++ {
					go func() {
						startWg.Done()
						startWg.Wait()
						f()
						doneWg.Done()
					}()
				}
			}
			// when
			startTogether(spec.readerCount, func() { randomReadFn[rand.Intn(len(randomReadFn)-1)](group) })
			startTogether(spec.writerCount, func() {
				group.reconcileEndpoints(
					map[string]endpoint{myModel: {address: myAddr}},
				)
			})
			doneWg.Wait()
		})
	}
}

func TestBlockAndWaitForEndpoints(t *testing.T) {
	var completed atomic.Int32
	var startWg, doneWg sync.WaitGroup
	startTogether := func(n int, f func()) {
		startWg.Add(n)
		doneWg.Add(n)
		for i := 0; i < n; i++ {
			go func() {
				startWg.Done()
				startWg.Wait()
				f()
				completed.Add(1)
				doneWg.Done()
			}()
		}
	}
	group := newEndpointGroup(v1.LoadBalancing{PrefixHash: v1.PrefixHash{Replication: 100}})
	ctx := context.TODO()
	startTogether(100, func() {
		group.getBestAddr(ctx, &apiutils.Request{}, false)
	})
	startWg.Wait()

	// when broadcast triggered
	group.reconcileEndpoints(
		map[string]endpoint{rand.String(4): {}},
	)
	// then
	doneWg.Wait()
	assert.Equal(t, int32(100), completed.Load())
}

func TestAbortOnCtxCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	var startWg, doneWg sync.WaitGroup
	startWg.Add(1)
	doneWg.Add(1)
	go func(t *testing.T) {
		startWg.Wait()
		endpoint := newEndpointGroup(v1.LoadBalancing{PrefixHash: v1.PrefixHash{Replication: 100}})
		_, f, err := endpoint.getBestAddr(ctx, &apiutils.Request{}, false)
		defer f()
		require.Error(t, err)
		doneWg.Done()
	}(t)
	startWg.Done()
	cancel()

	doneWg.Wait()
}

func TestReconcileUpdatesEndpointAddress(t *testing.T) {
	lb := v1.LoadBalancing{Strategy: v1.LeastLoadStrategy}
	g := newEndpointGroup(lb)
	g.reconcileEndpoints(map[string]endpoint{"pod": {address: "old.example:8000"}})
	req := &apiutils.Request{LoadBalancing: lb}
	_, finishOld, err := g.getBestAddr(context.Background(), req, false)
	require.NoError(t, err)
	inFlight := g.endpoints["pod"].inFlight

	g.reconcileEndpoints(map[string]endpoint{"pod": {address: "new.example:8000"}})
	address, finishNew, err := g.getBestAddr(context.Background(), req, false)
	require.NoError(t, err)
	assert.Equal(t, "new.example:8000", address)
	assert.Equal(t, []string{"new.example:8000"}, g.getAllAddrs())
	assert.Same(t, inFlight, g.endpoints["pod"].inFlight)
	assert.EqualValues(t, 2, inFlight.Load())
	assert.EqualValues(t, 2, g.totalInFlight.Load())
	finishNew()
	finishOld()
	assert.Zero(t, inFlight.Load())
	assert.Zero(t, g.totalInFlight.Load())
}

const (
	adapterTestPod  = "pod"
	adapterTestAddr = "10.0.0.1:8000"
	adapterTestName = "adapter-1"
)

// TestGetBestAddrRetriesAfterAdapterLoads ensures that a request which finds
// no suitable endpoint (e.g. the requested adapter is not loaded yet) is
// re-evaluated once the endpoint set changes, instead of blocking on endpoint
// broadcasts until the context is cancelled.
func TestGetBestAddrRetriesAfterAdapterLoads(t *testing.T) {
	lb := v1.LoadBalancing{Strategy: v1.LeastLoadStrategy}
	g := newEndpointGroup(lb)
	// A single ready endpoint that does not yet serve the requested adapter.
	g.reconcileEndpoints(map[string]endpoint{
		adapterTestPod: {address: adapterTestAddr, adapters: map[string]struct{}{}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := &apiutils.Request{Adapter: adapterTestName, LoadBalancing: lb}

	type result struct {
		addr string
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		// Start in the wait path so the test does not depend on whether the
		// updater below runs before or after the first selection attempt.
		addr, done, err := g.getBestAddr(ctx, req, true)
		if done != nil {
			done()
		}
		resCh <- result{addr: addr, err: err}
	}()

	// Keep broadcasting endpoint changes while the adapter is now present.
	// A correct implementation re-selects on the first change and returns the
	// endpoint; the buggy one keeps waiting for further broadcasts forever.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			g.reconcileEndpoints(map[string]endpoint{
				adapterTestPod: {address: adapterTestAddr, adapters: map[string]struct{}{adapterTestName: {}}},
			})
			time.Sleep(5 * time.Millisecond)
		}
	}()

	select {
	case res := <-resCh:
		require.NoError(t, res.err)
		assert.Equal(t, adapterTestAddr, res.addr)
	case <-time.After(3 * time.Second):
		t.Fatal("getBestAddr never returned after the adapter became available")
	}
}

// TestGetBestAddrSingleChangeIsNotMissed checks that one endpoint update is
// enough to unblock a waiting request, regardless of whether it lands before
// the selection attempt or after it: the request must either see the adapter
// or be woken up by the broadcast for that update.
func TestGetBestAddrSingleChangeIsNotMissed(t *testing.T) {
	lb := v1.LoadBalancing{Strategy: v1.LeastLoadStrategy}
	g := newEndpointGroup(lb)
	g.reconcileEndpoints(map[string]endpoint{
		adapterTestPod: {address: adapterTestAddr, adapters: map[string]struct{}{}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req := &apiutils.Request{Adapter: adapterTestName, LoadBalancing: lb}

	errCh := make(chan error, 1)
	addrCh := make(chan string, 1)
	go func() {
		addr, done, err := g.getBestAddr(ctx, req, false)
		done()
		addrCh <- addr
		errCh <- err
	}()

	g.reconcileEndpoints(map[string]endpoint{
		adapterTestPod: {address: adapterTestAddr, adapters: map[string]struct{}{adapterTestName: {}}},
	})

	require.NoError(t, <-errCh, "request missed the only endpoint change")
	assert.Equal(t, adapterTestAddr, <-addrCh)
}
