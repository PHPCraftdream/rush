package hub

import (
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// Breaking change: start a goroutine per item in DispatchOrdered instead of one per lane.
func TestDispatchOrderedKeepsOrderPerSessionOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClient(NewHub(), nil)
		release := make(chan struct{})
		var ran []string
		c.DispatchOrdered("enqueue", "", "a", func() { <-release; ran = append(ran, "a1") })
		synctest.Wait()
		c.DispatchOrdered("edit", "", "a", func() { ran = append(ran, "a2") })
		c.DispatchOrdered("remove", "", "a", func() { ran = append(ran, "a3") })
		c.DispatchOrdered("enqueue", "", "b", func() { ran = append(ran, "b1") })
		synctest.Wait()
		require.Equal(t, []string{"b1"}, ran, "another session goes on, the same one waits")
		close(release)
		synctest.Wait()
		require.Equal(t, []string{"b1", "a1", "a2", "a3"}, ran)
		close(c.workQueue)
		c.workers.Wait()
	})
}

// Breaking change: drop workSem from the worker loop, so lanes come on top of the twelve workers.
func TestOrderedLanesShareTheHandlerCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClient(NewHub(), nil)
		release := make(chan struct{})
		var running atomic.Int32
		hold := func() { running.Add(1); <-release }
		for i := range workerPoolSize {
			c.Dispatch("work", "", hold)
			synctest.Wait()
			c.DispatchOrdered("queue", "", strconv.Itoa(i), hold)
		}
		synctest.Wait()
		require.EqualValues(t, maxConcurrentHandlersPerConn, running.Load())
		close(release)
		close(c.workQueue)
		c.workers.Wait()
		require.EqualValues(t, 2*workerPoolSize, running.Load())
	})
}

// Breaking change: blocking ordered admission deadlocks readPump before its overload reply.
func TestDispatchOrderedOverloadDoesNotBlockReader(t *testing.T) {
	c := newClient(NewHub(), nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	c.DispatchOrdered("first", "", "session-a", func() { close(entered); <-release })
	<-entered
	for i := 1; i < workerPoolSize+workQueueDepth; i++ {
		c.DispatchOrdered("fill", "", "session-a", func() {})
	}
	c.DispatchOrdered("overflow", "overflow", "session-a", func() {})
	require.Len(t, c.send, 1)
	close(release)
	close(c.workQueue)
	c.workers.Wait()
}
