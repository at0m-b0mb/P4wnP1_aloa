//go:build linux
// +build linux

package service

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/mame82/P4wnP1_aloa/common_web"
	pb "github.com/mame82/P4wnP1_aloa/proto"
)

// groupLoopRig runs a real event manager and trigger engine, plus an observer
// that counts every group-receive event on group g.
func groupLoopRig(t *testing.T) (svc *Service, tam *TriggerActionManager, count *int64) {
	t.Helper()
	svc = &Service{SubSysEvent: NewEventManager(20)}
	svc.SubSysEvent.Start()
	tam = NewTriggerActionManager(svc)
	tam.Start()
	t.Cleanup(tam.Stop)
	// The event manager is not stopped: Stop closes its queue, and a send
	// still in flight would then panic on a closed channel. Its goroutines
	// end with the test binary.

	obs := svc.SubSysEvent.RegisterReceiver(common_web.EVT_TRIGGER)
	t.Cleanup(obs.Cancel)
	count = new(int64)
	go func() {
		for {
			select {
			case evt := <-obs.EventQueue:
				if evt == nil {
					return
				}
				if g, _, err := DeconstructEventTriggerGroupReceive(evt); err == nil && g == "g" {
					atomic.AddInt64(count, 1)
				}
			case <-obs.Ctx.Done():
				return
			}
		}
	}()
	return svc, tam, count
}

func loopTrigger(group string, value int32) *pb.TriggerAction {
	return &pb.TriggerAction{
		IsActive: true,
		Trigger:  &pb.TriggerAction_GroupReceive{GroupReceive: &pb.TriggerGroupReceive{GroupName: group, Value: value}},
		Action:   &pb.TriggerAction_GroupSend{GroupSend: &pb.ActionGroupSend{GroupName: group, Value: value}},
	}
}

// waitQuiet waits until count has not moved for quiet, or fails after max.
func waitQuiet(t *testing.T, count *int64, quiet, max time.Duration) int64 {
	t.Helper()
	deadline := time.Now().Add(max)
	last, since := atomic.LoadInt64(count), time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if n := atomic.LoadInt64(count); n != last {
			last, since = n, time.Now()
			continue
		}
		if time.Since(since) >= quiet && atomic.LoadInt32(&groupSendInFlight) == 0 {
			return last
		}
	}
	t.Fatalf("group events still flowing after %v (%d so far): the loop was not cut", max, atomic.LoadInt64(count))
	return 0
}

// A trigger on group g that sends to g used to loop forever, one goroutine
// per hop. The hop count now cuts it after maxGroupSendHops sends.
func TestGroupSendSelfLoopIsCut(t *testing.T) {
	svc, tam, count := groupLoopRig(t)
	if _, err := tam.AddTriggerAction(loopTrigger("g", 1)); err != nil {
		t.Fatal(err)
	}
	svc.SubSysEvent.Emit(ConstructEventTriggerGroupReceive("g", 1))

	got := waitQuiet(t, count, 500*time.Millisecond, 10*time.Second)
	// The original event, then exactly maxGroupSendHops trigger-driven sends.
	if want := int64(1 + maxGroupSendHops); got != want {
		t.Errorf("self-loop produced %d group events, want %d", got, want)
	}

	// The engine is still alive and not wedged: a fresh send from outside
	// (hop 0) runs its own full, bounded chain.
	before := got
	svc.SubSysEvent.Emit(ConstructEventTriggerGroupReceive("g", 1))
	if got := waitQuiet(t, count, 500*time.Millisecond, 10*time.Second); got-before != int64(1+maxGroupSendHops) {
		t.Errorf("second chain produced %d events, want %d", got-before, 1+maxGroupSendHops)
	}
}

// Two triggers that fan out on the same group used to grow goroutines without
// bound. The hop limit bounds the chain and the in-flight cap bounds the
// fan-out inside it; either way it has to stop.
func TestGroupSendFanOutIsBounded(t *testing.T) {
	svc, tam, count := groupLoopRig(t)
	for i := 0; i < 2; i++ {
		if _, err := tam.AddTriggerAction(loopTrigger("g", 1)); err != nil {
			t.Fatal(err)
		}
	}
	svc.SubSysEvent.Emit(ConstructEventTriggerGroupReceive("g", 1))
	got := waitQuiet(t, count, time.Second, 20*time.Second)
	// 1 + 2 + 4 + ... + 2^8 = 511 if nothing is dropped for being in flight.
	if got > 511 || got < 1+maxGroupSendHops {
		t.Errorf("fan-out produced %d group events, want between %d and 511", got, 1+maxGroupSendHops)
	}
}

func TestGroupSendHopsReadsOnlyGroupEvents(t *testing.T) {
	if h := groupSendHops(constructEventTriggerGroupReceiveHops("g", 1, 5)); h != 5 {
		t.Errorf("hops = %d, want 5", h)
	}
	if h := groupSendHops(ConstructEventTriggerGroupReceive("g", 1)); h != 0 {
		t.Errorf("an API-sent group event has hops %d, want 0", h)
	}
	// A DHCP lease event has a fourth value too (a string). It is not a hop.
	if h := groupSendHops(ConstructEventTriggerDHCPLease("usbeth", "00:11:22:33:44:55", "172.16.0.2", "host")); h != 0 {
		t.Errorf("a DHCP lease event read as %d hops", h)
	}
	if h := groupSendHops(constructEventTriggerGroupReceiveHops("g", 1, -3)); h != 0 {
		t.Errorf("negative hops read as %d", h)
	}
	if g, v, err := DeconstructEventTriggerGroupReceive(constructEventTriggerGroupReceiveHops("g", 7, 2)); err != nil || g != "g" || v != 7 {
		t.Errorf("the hop value broke the three-value reader: %q %d %v", g, v, err)
	}
}
