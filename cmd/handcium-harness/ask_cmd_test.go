package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

func TestAskRefusesNothingAndTooMuchBeforeTheBrowser(t *testing.T) {
	for name, in := range map[string]string{"empty": " \n", "too long": strings.Repeat("a", askLongest+1)} {
		var out, errOut bytes.Buffer
		if code := runAsk(context.Background(), nil, strings.NewReader(in), &out, &errOut); code != askUsage || out.Len() != 0 {
			t.Fatalf("%s: code %d, out %q", name, code, out.String())
		}
	}
	if code := runAsk(context.Background(), []string{"two", "questions"}, strings.NewReader("x"), &bytes.Buffer{}, &bytes.Buffer{}); code != askUsage {
		t.Fatalf("code %d", code)
	}
}

func TestAliveKnowsThisProcessAndNoOther(t *testing.T) {
	if !alive(os.Getpid()) || alive(0) || alive(-5) {
		t.Fatal("wrong about a process")
	}
}
