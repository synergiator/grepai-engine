package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The composition helper is unit-tested, but the field it builds only proves
// itself when the kernel applies both halves. Setpgid and Credential are
// separate fields of SysProcAttr and the child applies them in a fixed order;
// if setuid ran after setpgid in a way that lost the group, the pass would be
// uncancellable exactly when it runs as an adopted owner - the common case in
// the live container, which runs as root over user-owned checkouts.
//
// Root only: adopting another uid is the point.
func TestGroupKillSurvivesAdoptingAnotherUid(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("must run as root to adopt another uid")
	}
	dir, err := os.MkdirTemp("", "adopt-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	// The child runs as uid 1001, so it must be able to write its pid file.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}

	pidFile := filepath.Join(dir, "grandchild.pid")
	bin := filepath.Join(dir, "grepai")
	script := "#!/bin/sh\nsleep 600 &\necho $! > " + pidFile + "\nsleep 600\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ix := &Indexer{cfg: Config{Workspace: "code", PassTimeout: 400 * time.Millisecond}}
	ix.grepaiBin = bin

	own := Ownership{UID: 1001, GID: 100, Groups: []int{100}}
	if own.credential() == nil {
		t.Fatal("credential was nil, so this test would not exercise adoption")
	}

	ctx, cancel := context.WithTimeout(context.Background(), ix.cfg.PassTimeout)
	defer cancel()
	start := time.Now()
	err = ix.invokeGrepaiIndex(ctx, dir, own)
	if err == nil {
		t.Fatal("hung child reported success")
	}
	if !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("deadline not named: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("returned after %s: the group was not killed promptly", elapsed)
	}

	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("child as uid 1001 did not record its grandchild: %v", readErr)
	}
	pid := strings.TrimSpace(string(raw))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	n, _ := strconv.Atoi(pid)
	t.Fatalf("grandchild %d (started as uid 1001) survived the deadline: Setpgid was lost when the credential was adopted", n)
}
