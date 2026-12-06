//go:build linux
// +build linux

package hid

import (
	"context"
	"sync"
	"testing"
	"time"
)

// recordingHandler checks the running list at the moment JOB_STARTED arrives,
// which is what the console does when it re-lists jobs on that event.
type recordingHandler struct {
	ctl *HIDController
	mu  sync.Mutex
	// runningAtStart is how many jobs GetAllBackgroundJobs listed when each
	// JOB_STARTED was emitted.
	runningAtStart []int
}

func (h *recordingHandler) HandleEvent(ev Event) {
	if ev.Type != EventType_JOB_STARTED {
		return
	}
	jobs, _ := h.ctl.GetAllBackgroundJobs()
	found := 0
	for _, j := range jobs {
		if j == ev.Job {
			found = 1
		}
	}
	h.mu.Lock()
	h.runningAtStart = append(h.runningAtStart, found)
	h.mu.Unlock()
}

var (
	testCtlOnce sync.Once
	testCtl     *HIDController
	testHandler *recordingHandler
)

// testController returns the (singleton) controller with one recording
// handler, installed once: swapping handlers between tests raced with the
// previous test's jobs still emitting their final events.
func testController(t *testing.T) (*HIDController, *recordingHandler) {
	t.Helper()
	testCtlOnce.Do(func() {
		// No keyboard and no mouse: the VM machinery needs neither.
		ctl, err := NewHIDController(context.Background(), "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		testCtl = ctl
		testHandler = &recordingHandler{ctl: ctl}
		ctl.SetEventHandler(testHandler)
	})
	if testCtl == nil {
		t.Fatal("no controller")
	}
	testHandler.mu.Lock()
	testHandler.runningAtStart = nil
	testHandler.mu.Unlock()
	t.Cleanup(testCtl.CancelAllBackgroundJobs)
	return testCtl, testHandler
}

func waitNotRunning(t *testing.T, ctl *HIDController, job *AsyncOttoJob) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jobs, _ := ctl.GetAllBackgroundJobs()
		still := false
		for _, j := range jobs {
			if j == job {
				still = true
			}
		}
		if !still {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d never left the running list", job.Id)
}

// A job must be in the running list when JOB_STARTED is announced, and its
// result must still be retrievable after it has left that list -- which is
// exactly the order the panel and the console ask in.
func TestJobListedAtStartAndResultKeptAfterFinish(t *testing.T) {
	ctl, h := testController(t)
	job, err := ctl.StartScriptAsBackgroundJob(context.Background(), "delay(50); return 42;", true)
	if err != nil {
		t.Fatal(err)
	}
	waitNotRunning(t, ctl, job)

	h.mu.Lock()
	seen := append([]int(nil), h.runningAtStart...)
	h.mu.Unlock()
	if len(seen) != 1 || seen[0] != 1 {
		t.Errorf("the job was not in the running list when JOB_STARTED fired: %v", seen)
	}

	got, err := ctl.GetBackgroundJobByID(job.Id)
	if err != nil {
		t.Fatalf("finished job not found by ID: %v", err)
	}
	val, err := ctl.WaitBackgroundJobResult(context.Background(), got)
	if err != nil {
		t.Fatalf("result of a finished job: %v", err)
	}
	if n, _ := val.ToInteger(); n != 42 {
		t.Errorf("result %v, want 42", val)
	}
}

// Many jobs started at once must never share a VM: each VM is claimed in
// one step, so at most MAX_VM start and each runs on its own VM.
func TestConcurrentStartsNeverShareAVM(t *testing.T) {
	ctl, _ := testController(t)
	const n = MAX_VM * 3
	var wg sync.WaitGroup
	var mu sync.Mutex
	vms := map[int]int{}
	var jobs []*AsyncOttoJob
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			job, err := ctl.StartScriptAsBackgroundJob(ctx, "delay(2000);", true)
			if err != nil {
				return // no free VM: expected once the pool is full
			}
			id, verr := job.GetVMId()
			mu.Lock()
			defer mu.Unlock()
			jobs = append(jobs, job)
			if verr == nil {
				vms[id]++
			}
		}()
	}
	wg.Wait()
	if len(jobs) > MAX_VM {
		t.Errorf("%d jobs started on a pool of %d VMs", len(jobs), MAX_VM)
	}
	for id, c := range vms {
		if c > 1 {
			t.Errorf("VM %d was handed %d jobs at once", id, c)
		}
	}
	// IDs are unique even when jobs start together.
	ids := map[int]bool{}
	for _, j := range jobs {
		if ids[j.Id] {
			t.Errorf("job ID %d handed out twice", j.Id)
		}
		ids[j.Id] = true
	}
	cancel()
	for _, j := range jobs {
		waitNotRunning(t, ctl, j)
	}
}

// A plain string run without the self-invoking wrapper used to never run and
// never finish, so waiting on it blocked forever.
func TestStringSourceWithoutWrapperRuns(t *testing.T) {
	ctl, _ := testController(t)
	done := make(chan struct{})
	var val int64
	go func() {
		defer close(done)
		v, err := ctl.vmPool[0].Run(context.Background(), "20 + 22", false)
		if err == nil {
			val, _ = v.ToInteger()
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a string run without the wrapper never finished")
	}
	if val != 42 {
		t.Errorf("result %d, want 42", val)
	}
}

// A cancelled job stays in the running list until its VM has actually
// stopped, then moves to the finished jobs.
func TestCancelledJobLeavesListWhenStopped(t *testing.T) {
	ctl, _ := testController(t)
	job, err := ctl.StartScriptAsBackgroundJob(context.Background(), "delay(10000);", true)
	if err != nil {
		t.Fatal(err)
	}
	job.Cancel()
	waitNotRunning(t, ctl, job)
	if _, err := ctl.GetBackgroundJobByID(job.Id); err != nil {
		t.Errorf("cancelled job not kept with the finished jobs: %v", err)
	}
	if _, err := job.WaitResult(); err == nil {
		t.Error("a cancelled job reported success")
	}
}
