package setup

import (
	"bufio"
	"strings"
	"testing"
)

func TestFunnelChoiceDefaultsLocal(t *testing.T) {
	for _, input := range []string{"\n", "no\n", "n\n", "N\n", "No\n", "   \n"} {
		enable, valid := funnelChoice(input)
		if !valid || enable {
			t.Fatalf("funnelChoice(%q) = %v, %v; want local only", input, enable, valid)
		}
	}
	for _, input := range []string{"y\n", "yes\n", "Y\n", "YES\n"} {
		enable, valid := funnelChoice(input)
		if !valid || !enable {
			t.Fatalf("funnelChoice(%q) = %v, %v; want explicit opt in", input, enable, valid)
		}
	}
	for _, input := range []string{"perhaps", "perhaps\n", "off\n", "1\n"} {
		enable, valid := funnelChoice(input)
		if valid || enable {
			t.Fatalf("ambiguous input accepted: %q, %v, %v", input, enable, valid)
		}
	}
}

func TestCLIPromptRequiresExplicitOptIn(t *testing.T) {
	for _, tc := range []struct {
		input   string
		want    string
		wantErr bool
	}{
		{input: "\n", want: "local"},
		{input: "no\n", want: "local"},
		{input: "N\n", want: "local"},
		{input: "", want: "local"},
		{input: "maybe\nno\n", want: "local"},
		{input: "maybe", want: "local", wantErr: true},
		{input: "y\n", want: "tailscale"},
		{input: "no\ny\n", want: "local"},
	} {
		got, err := chooseFunnelMode(bufio.NewReader(strings.NewReader(tc.input)))
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("input %q: mode = %q, err = %v; want %q, error %v", tc.input, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestLocalOnlyRejectsExistingHandciumRoute(t *testing.T) {
	err := requireLocalOnly(TailscaleState{Running: true, FunnelActive: true, FunnelStatusKnown: true, FunnelURL: "https://synthetic.ts.net"}, 9888)
	if err == nil || !strings.Contains(err.Error(), "9888") || !strings.Contains(err.Error(), "no route was changed") {
		t.Fatalf("existing public route was not disclosed with remediation: %v", err)
	}
	for _, state := range []TailscaleState{
		{},
		{Running: true, FunnelStatusKnown: true, DNSName: "synthetic.tailnet"},
		{Running: true, FunnelStatusKnown: true, FunnelURL: "https://other-route.ts.net"},
	} {
		if err := requireLocalOnly(state, 9888); err != nil {
			t.Fatalf("ordinary or unrelated Tailscale state blocked local setup: %v", err)
		}
	}
}

func TestLegacyUIModeIsLocalAndRequiresExplicitRemoteValue(t *testing.T) {
	markup := strings.NewReplacer("'", "\"").Replace(string(wizardHTML))
	if !strings.Contains(markup, `mode = "local"`) {
		t.Fatal("legacy browser wizard does not default to local only")
	}
	for _, unwanted := range []string{"mode = \"tailscale\",", "checked funnel", "default funnel"} {
		if strings.Contains(strings.ToLower(markup), unwanted) {
			t.Fatalf("legacy browser wizard contains an unsafe default: %s", unwanted)
		}
	}
}
