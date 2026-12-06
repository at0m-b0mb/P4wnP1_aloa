// +build linux

package hid

import (
	"github.com/robertkrimen/otto"
	"errors"
	"fmt"
	"sync"
	"log"
	"context"
	"encoding/json"
	"runtime/debug"
	"sync/atomic"
)

// Counters for VM and job IDs. Atomic because jobs are started from RPC
// handlers and trigger actions on different goroutines at once, and a plain
// ++ could hand two jobs the same ID -- after which GetBackgroundJobByID
// returns whichever it meets first.
var vmNum int64 = 0
var jobNum int64 = 0


type AsyncOttoJob struct {
	ctx            context.Context
	Cancel         context.CancelFunc
	executingVM    *AsyncOttoVM
	Id             int
	Source         interface{}
	finishedNotify chan struct{}
	isFinished bool //finishedNotify could only be used to signal finish (blocking wait for chanel close), not for non blocking polling, thus we add a state var
	ResultErr      error
	ResultValue    otto.Value
	finishOnce     sync.Once
}

func (job *AsyncOttoJob) Result() interface{} {
	goRes,_ := job.ResultValue.Export() //error is always nil (otto doc)
	return goRes
}

// SetFinished is idempotent: a script that crashes after its result was
// stored reaches it a second time from the recover path, and closing
// finishedNotify twice would itself panic.
func (job *AsyncOttoJob) SetFinished() {
	job.finishOnce.Do(func() {
		job.executingVM = nil //avoid accessing the vm from this job again
		job.isFinished = true
		// we call the cancelFunc, this would only issue an interrupt to the vm, in case the VM would still be set executingVM, but assures ctx.Done listener could react
		// to the finished Job
		job.Cancel()
		close(job.finishedNotify)
	})
}

func (job *AsyncOttoJob) WaitFinished() {
	<-job.finishedNotify
}

func (job *AsyncOttoJob) GetVMId() (vmID int, err error) {
	if vm:=job.executingVM; vm == nil {
		return -1, errors.New("Not assigned to VM")
	} else {
		return vm.Id, nil
	}

}


func (job *AsyncOttoJob) WaitResult()  (otto.Value, error) {
	job.WaitFinished()
	return job.ResultValue, job.ResultErr
}


func (job *AsyncOttoJob) ResultJsonString() (string, error) {
	goRes := job.Result() //error is always nil (otto doc)
	json, err := json.Marshal(goRes)
	if err != nil {return "",err}
	return string(json),nil
}

type AsyncOttoVM struct {
	vm           *otto.Otto
	isWorking    bool
	sync.Mutex
	Id int
	eventHandler EventHandler
}

func (avm *AsyncOttoVM) HandleEvent(event Event) {
	fmt.Printf("!!! AsyncOtto Event: %+v\n", event)
}

func (avm *AsyncOttoVM) SetEventHandler(handler EventHandler) {
	avm.eventHandler = handler
}

func (avm *AsyncOttoVM) SetDefaultHandler() {
	avm.SetEventHandler(avm)
}

func (avm *AsyncOttoVM) emitEvent(event Event) {
	if avm.eventHandler == nil { return }
	avm.eventHandler.HandleEvent(event)
}

func NewAsyncOttoVM(vm *otto.Otto) *AsyncOttoVM {
	vm.Interrupt = make(chan func(), 1) //set Interrupt channel
	res := &AsyncOttoVM{
		isWorking:   false,
		vm:          vm,
		Id:          int(atomic.AddInt64(&vmNum, 1) - 1),
	}
	res.SetDefaultHandler()
	return res
}

func NewAsyncOttoVMClone(vm *otto.Otto) *AsyncOttoVM {
	return NewAsyncOttoVM(vm.Copy())
}

// A POINTER receiver. This was a value receiver, so every call copied the
// whole struct -- the embedded mutex included -- and locked the copy: the lock
// protected nothing, and copying a mutex while another goroutine held it
// could hand back one that is locked forever.
func (avm *AsyncOttoVM) IsWorking() bool {
	avm.Lock()
	res := avm.isWorking
	avm.Unlock()
	return res
}

func (avm *AsyncOttoVM) SetWorking(working bool) {
	avm.Lock()
	avm.isWorking = working
	avm.Unlock()
	fmt.Printf("VM %d set to isWorking: %v\n", avm.Id, working)
	return
}

// tryClaim marks the VM working if it was idle, in one step under its lock,
// and reports whether this caller got it. Checking IsWorking and then calling
// SetWorking was two steps, and two triggers firing together could both see
// the VM idle and run two scripts on one otto VM, which is not safe for
// concurrent use.
func (avm *AsyncOttoVM) tryClaim() bool {
	avm.Lock()
	defer avm.Unlock()
	if avm.isWorking {
		return false
	}
	avm.isWorking = true
	return true
}

func (avm *AsyncOttoVM) RunAsync(ctx context.Context, src interface{}, anonymousSelfInvoked bool) (job *AsyncOttoJob, err error) {
	if !avm.tryClaim() {
		// The %d had no argument, so this error reached the operator as
		// "VM %!d(MISSING) couldn't start new job" -- losing the one fact in
		// it that identifies which VM is busy. Same cause as the recursion in
		// keyboard.go: vet has never run against this package.
		return job, fmt.Errorf("VM %d couldn't start new job, because it is still running one", avm.Id)
	}
	return avm.runClaimed(ctx, src, anonymousSelfInvoked), nil
}

// runClaimed starts a job on a VM the caller has already claimed (tryClaim).
func (avm *AsyncOttoVM) runClaimed(ctx context.Context, src interface{}, anonymousSelfInvoked bool) (job *AsyncOttoJob) {
	//create job
	jobID := int(atomic.AddInt64(&jobNum, 1)) //jobs start from 1 not 0
	ctx,cancel := context.WithCancel(ctx)
	job = &AsyncOttoJob{
		Id:             jobID,
		ctx:            ctx,
		Cancel:         cancel,
		executingVM:    avm,
		Source:         src,
		finishedNotify: make(chan struct{}),
	}

	fmt.Printf("RunAsync called for VM %d\n", avm.Id)

	go func(avm *AsyncOttoVM) {
		select {
		case <-job.ctx.Done():
			if job.executingVM != nil {
				fmt.Printf("Job %d received IRQ, sending to VM%d\n", job.Id, avm.Id)
				job.executingVM.vm.Interrupt  <- func() {
					log.Printf("VM %d EXECUTED INTERRUPT FUNCTION\n", avm.Id)
					panic(haltirq)
				}
			} else {
				fmt.Printf("Job %d received IRQ, NOT sending to VM as not attached to any\n", job.Id)
			}
		}
	}(avm)

	go func(avm *AsyncOttoVM) {
		defer func() { //runs after avm.vm.Run() returns (because script finished or was interrupted)
			defer avm.SetWorking(false)
			if caught := recover(); caught != nil {
				fmt.Printf("VM %d CAUGHT INTERRUPT, ENDING JOB %d\n", avm.Id, job.Id)
				if caught == haltirq {
					job.ResultErr = errors.New(fmt.Sprintf("Execution of job %d on VM %d interrupted\n", job.Id, avm.Id))

					avm.emitEvent(Event{
						Job:job,
						Vm:job.executingVM,
						Type:EventType_JOB_CANCELLED,
						Message:"Script execution cancelled",
					})

					// signal Job finished
					job.SetFinished()
					return
				}
				// Any other panic ends THIS JOB, not the service. It used to be
				// re-raised, and this goroutine has no recover above it, so one
				// misbehaving native call took down the root process that owns
				// USB, WiFi and the console.
				log.Printf("VM %d: job %d crashed: %v\n%s", avm.Id, job.Id, caught, debug.Stack())
				job.ResultErr = fmt.Errorf("execution of job %d on VM %d crashed: %v", job.Id, avm.Id, caught)
				avm.emitEvent(Event{
					Job:     job,
					Vm:      avm,
					Type:    EventType_JOB_FAILED,
					Message: "Script execution crashed",
				})
				job.SetFinished()
			}
			return
		}()

		fmt.Printf("START JOB %d SCRIPT ON VM %d\n", job.Id, avm.Id) //DEBUG

		//short pre-run to set JobID and VMID (ignore errors)
		avm.vm.Run(fmt.Sprintf("JID=%d;VMID=%d;\n", job.Id, avm.Id))

		// try to wrap source into a anonymous, self-invoked function, to avoid polluting global scope (only if source is string)
		if src, isString := job.Source.(string); isString {
			if anonymousSelfInvoked {
				src = fmt.Sprintf("(function() {\n%s\n})();",src)
			}
			// Run it either way. A string with anonymousSelfInvoked false was
			// never run and never finished, so anything waiting on the job
			// waited forever.
			job.ResultValue, job.ResultErr = avm.vm.Run(src) //store result
			job.SetFinished()                                // signal job finished
		} else {
			job.ResultValue, job.ResultErr = avm.vm.Run(job.Source) //store result
			job.SetFinished()                                       // signal job finished
		}

		//Emit event + print DEBUG
		evRes := Event{ Vm: avm, Job: job }
		//evRes.ScriptSource,_ = job.Source.(string) //if string, attach source to event
		if job.ResultErr == nil {
			jRes,jErr := job.ResultJsonString()
			if jErr == nil {
				evRes.Type = EventType_JOB_SUCCEEDED
				evRes.Message = fmt.Sprintf("JOB %d on VM %d SUCCEEDED WITH RESULT: %s", job.Id, avm.Id, jRes)
				// The RESULT stays out of the journal. It goes to the client in
				// the event above, which is the channel the operator asked for
				// and is authenticated; stdout here is the journal, which keeps
				// it on the card forever.
				//
				// This is the payload's output, not its source -- a recon
				// script returns hostnames, usernames and network config, and
				// any script can return something it read. Audit finding S3:
				// same class as the source leak, a different copy of it.
				//
				// Errors below are deliberately still printed in full: they
				// describe the operator's own script and are the main thing to
				// debug with, whereas the result describes the target.
				fmt.Printf("JOB %d on VM %d SUCCEEDED WITH RESULT: %d bytes\n", job.Id, avm.Id, len(jRes))
			} else {
				evRes.Type = EventType_JOB_SUCCEEDED
				evRes.Message = fmt.Sprintf("JOB %d on VM %d SUCCEEDED BUT RESULT COULDN'T BE MARSHALED TO JSON: %v", job.Id, avm.Id, jErr)
				fmt.Println(evRes.Message)
			}
		} else {
			evRes.Type = EventType_JOB_FAILED
			evRes.Message = fmt.Sprintf("JOB %d on VM %d FAILED: %v", job.Id, avm.Id, job.ResultErr)
			fmt.Println(evRes.Message)
		}
		avm.emitEvent(evRes)

	}(avm)

	return job
}


func (avm *AsyncOttoVM) Run(ctx context.Context,src interface{}, anonymousSelfInvoked bool) (val otto.Value, res error) {
	job,err := avm.RunAsync(ctx, src, anonymousSelfInvoked)
	if err != nil { return val,err }
	return job.WaitResult()
}
