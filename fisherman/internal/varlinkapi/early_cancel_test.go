package varlinkapi

import (
	"context"
	"testing"

	"github.com/tuna-os/fisherman/internal/varlink"
)

// slowProbe holds each Probe until release is closed or the check is
// cancelled, and counts the installs that reach the executor.
type slowProbe struct {
	*Mock
	probing  chan struct{}
	release  chan struct{}
	installs chan InstallPlan
}

func (p *slowProbe) Probe(ctx context.Context) (ProbeResult, error) {
	p.probing <- struct{}{}
	select {
	case <-p.release:
	case <-ctx.Done():
		return ProbeResult{}, ctx.Err()
	}
	return p.Mock.Probe(ctx)
}

func (p *slowProbe) Install(ctx context.Context, plan InstallPlan, rep Reporter) error {
	p.installs <- plan
	return p.Mock.Install(ctx, plan, rep)
}

func newSlowEnv(t *testing.T) (*env, *slowProbe) {
	t.Helper()
	e := newEnv(t, "")
	p := &slowProbe{Mock: e.mock, probing: make(chan struct{}, 8),
		release: make(chan struct{}), installs: make(chan InstallPlan, 8)}
	e.svc.exec = p // before the first call, so no handler reads it yet
	return e, p
}

func cancelInstall(t *testing.T, e *env) bool {
	t.Helper()
	var out struct{ WasInstalling bool }
	if err := e.client(t).Call(IfaceFisherman+".Cancel", nil, &out); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	return out.WasInstalling
}

// A Cancel while the daemon still checks the disks stops the install: the
// executor, which erases the disk, never starts.
func TestCancelDuringTheCheck(t *testing.T) {
	start := func(t *testing.T, e *env, method string, params any) *varlink.Stream {
		t.Helper()
		st, err := e.client(t).CallMore(method, params)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	cases := []struct {
		name, method string
		params       any
		check        func(t *testing.T, st *varlink.Stream)
	}{
		{"Install", IfaceFisherman + ".Install", map[string]any{"config": goodConfig(), "confirmed": true},
			func(t *testing.T, st *varlink.Stream) {
				var ev Event
				if _, err := st.Next(&ev); err != nil {
					t.Fatal(err)
				}
				if ev.Event != EvCancelled || ev.StepID != nil || ev.OverallPct != 0 {
					t.Fatalf("first event = %+v, want cancelled", ev)
				}
				if more, err := st.Next(&ev); more || err != nil {
					t.Fatalf("an event after cancelled: %v %+v", err, ev)
				}
			}},
		{"Run", IfaceSysInstall + ".Run", map[string]any{"node": "/dev/nvme0n1", "erase": true},
			func(t *testing.T, st *varlink.Stream) {
				var out RunOutput
				if _, err := st.Next(&out); callErr(err) != "io.systemd.System" {
					t.Fatalf("got %v %+v, want ECANCELED", err, out)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, p := newSlowEnv(t)
			st := start(t, e, tc.method, tc.params)
			<-p.probing
			if !cancelInstall(t, e) {
				t.Error("wasInstalling = false for an install in its check")
			}
			close(p.release)
			tc.check(t, st)
			if n := len(p.installs); n != 0 {
				t.Fatalf("%d installs reached the disk after the cancel", n)
			}
			// The cancel is used up: the next install runs.
			if cancelInstall(t, e) {
				t.Error("a second cancel found an install")
			}
			evs, err := install(t, e.client(t), goodConfig())
			if err != nil || evs[len(evs)-1].Event != EvComplete {
				t.Fatalf("retry: %v %+v", err, evs)
			}
		})
	}
}

// During the check a second install is refused, and a check that fails
// leaves the daemon idle.
func TestCheckHoldsAndReleasesTheDaemon(t *testing.T) {
	e, p := newSlowEnv(t)
	bad := goodConfig()
	bad["disk"] = "/dev/nope"
	st, err := e.client(t).CallMore(IfaceFisherman+".Install", map[string]any{"config": bad, "confirmed": true})
	if err != nil {
		t.Fatal(err)
	}
	<-p.probing
	if got := callMoreErr(t, e.client(t), IfaceFisherman+".Install",
		map[string]any{"config": goodConfig(), "confirmed": true}); got != IfaceFisherman+".InstallInProgress" {
		t.Fatalf("second install: %q", got)
	}
	close(p.release)
	var ev Event
	if _, err := st.Next(&ev); callErr(err) != IfaceFisherman+".InvalidConfig" {
		t.Fatalf("got %v, want InvalidConfig", err)
	}
	if got := callMoreErr(t, e.client(t), IfaceSysInstall+".Run",
		map[string]any{"node": "/dev/nope", "erase": true}); got != "io.systemd.System" {
		t.Fatalf("Run on a missing disk: %q", got)
	}
	if e.svc.isInstalling() {
		t.Fatal("a refused install left the daemon installing")
	}
	if evs, err := install(t, e.client(t), goodConfig()); err != nil || evs[len(evs)-1].Event != EvComplete {
		t.Fatalf("%v %+v", err, evs)
	}
}
