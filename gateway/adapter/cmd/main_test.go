package main

import (
	"strings"
	"testing"
)

// TestRunFailsClosedOnMissingConfig is the whole point of the entrypoint: bad
// provider configuration must return an error rather than start a server that
// answers nothing.
func TestRunFailsClosedOnMissingConfig(t *testing.T) {
	err := run(func(string) string { return "" })
	if err == nil {
		t.Fatal("run must fail with no configuration")
	}
	if !strings.Contains(err.Error(), "ADAPTER_PRIMARY_URL") {
		t.Fatalf("error should name the missing variable, got: %v", err)
	}
}

func TestRunNeverEchoesKey(t *testing.T) {
	env := func(k string) string {
		switch k {
		case "ADAPTER_PRIMARY_URL":
			return "https://primary.example/v1"
		case "ADAPTER_PRIMARY_MODEL":
			return "m"
		case "ADAPTER_PRIMARY_KEY":
			return "SENTINELKEY_DO_NOT_EMIT"
		case "ADAPTER_PRIMARY_AUTH":
			return "true"
		case "ADAPTER_LISTEN":
			// A port that cannot be bound makes run return without serving.
			return "256.256.256.256:1"
		}
		return ""
	}
	if err := run(env); err == nil {
		t.Fatal("want error for unbindable address")
	} else if strings.Contains(err.Error(), "SENTINELKEY_DO_NOT_EMIT") {
		t.Fatalf("error must never contain the key: %v", err)
	}
}
