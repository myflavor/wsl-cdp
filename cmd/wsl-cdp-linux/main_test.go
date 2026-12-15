package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInjectLifecycleTools(t *testing.T) {
	input := `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"click","inputSchema":{"type":"object"}}]}}`
	out := injectLifecycleTools([]byte(input))

	var msg struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Result  struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatalf("unmarshal patched response: %v", err)
	}
	if msg.JSONRPC != "2.0" || msg.ID != 2 {
		t.Fatalf("envelope changed: %+v", msg)
	}
	names := make(map[string]bool)
	for _, tool := range msg.Result.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"click", lifecycleStatus, lifecycleStart, lifecycleStop} {
		if !names[want] {
			t.Fatalf("missing tool %q in %v", want, names)
		}
	}
	if len(msg.Result.Tools) != 4 {
		t.Fatalf("expected 4 tools, got %d", len(msg.Result.Tools))
	}
}

func TestInjectLifecycleToolsIdempotent(t *testing.T) {
	input := `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"browser_status"}]}}`
	out := injectLifecycleTools([]byte(input))
	if string(out) != input {
		t.Fatalf("expected already-injected response to pass through, got %s", out)
	}
}

func TestInjectLifecycleToolsLeavesOtherResponsesUntouched(t *testing.T) {
	for _, input := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"hi"}}`,
		`{"jsonrpc":"2.0","id":3,"result":{"tools":"not-an-array"}}`,
	} {
		out := injectLifecycleTools([]byte(input))
		if string(out) != input {
			t.Fatalf("input %s was modified to %s", input, out)
		}
	}
}

func TestLifecycleToolDefinitions(t *testing.T) {
	if len(lifecycleTools) != 3 {
		t.Fatalf("expected 3 lifecycle tools, got %d", len(lifecycleTools))
	}
	for _, raw := range lifecycleTools {
		var def struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		}
		if err := json.Unmarshal(raw, &def); err != nil {
			t.Fatalf("invalid tool definition: %v", err)
		}
		if def.Name == "" || def.Description == "" {
			t.Fatalf("incomplete tool definition: %s", raw)
		}
		if def.InputSchema["type"] != "object" {
			t.Fatalf("expected object schema for %s", def.Name)
		}
	}
}

func TestParseGatewayRoutes(t *testing.T) {
	routes := strings.Join([]string{
		"Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT",
		"eth0\t00000000\t010013AC\t0003\t0\t0\t0\t00000000\t0\t0\t0",
		"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0",
	}, "\n")
	ip, err := parseGatewayRoutes(strings.NewReader(routes))
	if err != nil {
		t.Fatalf("parse routes: %v", err)
	}
	if ip != "172.19.0.1" {
		t.Fatalf("expected 172.19.0.1, got %s", ip)
	}
}

func TestParseGatewayRoutesMissing(t *testing.T) {
	routes := "Iface\tDestination\tGateway\neth0\t000013AC\t00000000\t0001\n"
	if _, err := parseGatewayRoutes(strings.NewReader(routes)); err == nil {
		t.Fatal("expected error without default gateway")
	}
}

func TestHasID(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{``, false},
		{`null`, false},
		{`1`, true},
		{`"abc"`, true},
	}
	for _, tc := range cases {
		if got := hasID(json.RawMessage(tc.id)); got != tc.want {
			t.Fatalf("hasID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}
