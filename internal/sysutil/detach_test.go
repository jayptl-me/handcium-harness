package sysutil

import (
	"os/exec"
	"reflect"
	"runtime"
	"testing"
)

func TestDetachProcess(t *testing.T) {
	cmd := exec.Command("true")
	DetachProcess(cmd)

	if runtime.GOOS == "windows" {
		if cmd.SysProcAttr != nil {
			t.Fatalf("expected nil SysProcAttr on windows, got %+v", cmd.SysProcAttr)
		}
		return
	}

	if cmd.SysProcAttr == nil {
		t.Fatal("expected non-nil SysProcAttr on unix")
	}
	field := reflect.ValueOf(cmd.SysProcAttr).Elem().FieldByName("Setsid")
	if !field.IsValid() || !field.Bool() {
		t.Fatalf("expected SysProcAttr.Setsid to be true on unix, got %+v", cmd.SysProcAttr)
	}
}
