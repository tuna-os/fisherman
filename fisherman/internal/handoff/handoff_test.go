package handoff

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fake struct {
	calls [][]string
	err   error
}

func (f *fake) Run(_ context.Context, name string, args ...string) error {
	f.calls = append(f.calls, append([]string{name}, args...))
	return f.err
}

func TestRebootShellsOut(t *testing.T) {
	f := &fake{}
	keeps, err := Handoff(context.Background(), f, ModeReboot, false)
	if err != nil {
		t.Fatal(err)
	}
	if keeps {
		t.Error("reboot ends the live session")
	}
	if len(f.calls) != 1 || strings.Join(f.calls[0], " ") != "systemctl reboot" {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestSoftRebootDeferred(t *testing.T) {
	for _, migrated := range []bool{false, true} {
		f := &fake{}
		if _, err := Handoff(context.Background(), f, ModeSoftReboot, migrated); !errors.Is(err, ErrDeferred) {
			t.Errorf("err = %v, want ErrDeferred", err)
		}
		if len(f.calls) != 0 {
			t.Errorf("a command ran before the mechanism lands: %v", f.calls)
		}
	}
}

func TestMigrateOnlyAfterAMigration(t *testing.T) {
	f := &fake{}
	if keeps, err := Handoff(context.Background(), f, ModeMigrate, true); err != nil || !keeps {
		t.Errorf("migrated: keeps = %v, err = %v; the session keeps running", keeps, err)
	}
	if keeps, err := Handoff(context.Background(), f, ModeMigrate, false); !errors.Is(err, ErrNotMigrated) || keeps {
		t.Errorf("block copy: keeps = %v, err = %v, want ErrNotMigrated", keeps, err)
	}
	if len(f.calls) != 0 {
		t.Errorf("migrate ran a command: %v", f.calls)
	}
}

func TestUnknownMode(t *testing.T) {
	if _, err := Handoff(context.Background(), &fake{}, "halt", true); err == nil {
		t.Error("unknown mode must fail")
	}
}

func TestDecide(t *testing.T) {
	for _, tc := range []struct {
		facts Facts
		mode  string
		why   string
	}{
		{Facts{Migrates: true}, ModeMigrate, ReasonBtrfsSeed},
		{Facts{Migrates: true, EL: true}, ModeMigrate, ReasonBtrfsSeed},
		{Facts{EL: true}, ModeSoftReboot, ReasonEL10},
		{Facts{}, ModeReboot, ReasonDefault},
	} {
		if mode, why := Decide(tc.facts); mode != tc.mode || why != tc.why {
			t.Errorf("%+v: got %s %s", tc.facts, mode, why)
		}
	}
}
