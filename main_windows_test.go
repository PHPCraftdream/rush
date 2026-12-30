package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
)

const lockReleaseMode = "RUSH_LOCK_RELEASE_TEST_MODE"

// Breaking change: removing releaseProcessJob would leave the released child tree subject to the CLI's kill-on-close job.
func TestLockReleaseCLI(t *testing.T) {
	switch os.Getenv(lockReleaseMode) {
	case "cli":
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Setenv(lockReleaseMode, "parent"); err != nil {
			t.Fatal(err)
		}
		os.Args = []string{exe, "lock", "run", os.Getenv("RUSH_LOCK_RELEASE_TEST_NAME"), "--timeout", "2s", "--on-stuck=release", "--", exe, "-test.run=^TestLockReleaseCLI$", "--", "parent"}
		main()
		return
	case "parent":
		if err := lockReleaseParent(); err != nil {
			t.Fatal(err)
		}
		return
	case "child":
		if err := lockReleaseHandshake('C'); err != nil {
			t.Fatal(err)
		}
		return
	case "":
	default:
		t.Fatalf("unexpected helper mode %q", os.Getenv(lockReleaseMode))
	}

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	base := t.TempDir()
	t.Setenv("TEMP", base)
	t.Setenv("TMP", base)
	workspace := filepath.Join(base, "workspace")
	dataDir := filepath.Join(base, "data")
	configDir := filepath.Join(base, "config")
	for _, dir := range []string{workspace, dataDir, configDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("lock-release-cli-%d-%d", os.Getpid(), time.Now().UnixNano())
	env := os.Environ()
	for key, value := range map[string]string{
		lockReleaseMode:               "cli",
		"RUSH_LOCK_RELEASE_TEST_ADDR": listener.Addr().String(),
		"RUSH_LOCK_RELEASE_TEST_NAME": name,
		"RUSH_LOCK_RELEASE_TEST_EXE":  exe,
		"RUSH_GLOBAL_DATA":            dataDir,
		"RUSH_TESTGUARD_ROOT":         base, // main() resolves the global state of this isolated folder
		"RUSH_GLOBAL_CONFIG":          configDir,
	} {
		env = lockReleaseSetEnv(env, key, value)
	}

	cli := exec.CommandContext(t.Context(), exe, "-test.run=^TestLockReleaseCLI$")
	cli.Dir, cli.Env = workspace, env
	cli.Stdout, cli.Stderr = os.Stdout, os.Stderr
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	cliDone := make(chan error, 1)
	go func() { cliDone <- cli.Wait() }()
	cliWaited := false
	defer func() {
		if !cliWaited {
			_ = cli.Process.Kill()
			select {
			case <-cliDone:
			case <-time.After(2 * time.Second):
			}
		}
	}()

	connections := make(map[byte]net.Conn, 2)
	defer func() {
		for _, conn := range connections {
			_ = conn.Close()
		}
	}()
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		conn, err := listener.Accept()
		if err != nil {
			t.Fatalf("waiting for parent/child handshake: %v", err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		var role [1]byte
		if _, err := conn.Read(role[:]); err != nil {
			_ = conn.Close()
			t.Fatalf("reading helper role: %v", err)
		}
		if role[0] != 'P' && role[0] != 'C' {
			_ = conn.Close()
			t.Fatalf("unexpected helper role %q", role[0])
		}
		if _, exists := connections[role[0]]; exists {
			_ = conn.Close()
			t.Fatalf("duplicate helper role %q", role[0])
		}
		connections[role[0]] = conn
	}

	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case err := <-cliDone:
		cliWaited = true
		if err != nil {
			t.Fatalf("lock CLI did not exit successfully after release: %v", err)
		}
	case <-timer.C:
		_ = cli.Process.Kill()
		select {
		case err := <-cliDone:
			cliWaited = true
			t.Fatalf("lock CLI did not exit within its bound (wait result %v)", err)
		case <-time.After(2 * time.Second):
			t.Fatal("lock CLI did not exit or terminate after kill")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handle, err := machinelock.Acquire(ctx, name, machinelock.Record{Command: "release test contender"}, 5*time.Second)
	if err != nil {
		t.Fatalf("acquiring lock after CLI release: %v", err)
	}
	defer handle.Release()

	for _, role := range []byte{'P', 'C'} {
		if _, err := connections[role].Write([]byte{'G'}); err != nil {
			t.Fatalf("handshaking with helper %q after release: %v", role, err)
		}
	}
	for _, role := range []byte{'P', 'C'} {
		var done [1]byte
		if _, err := connections[role].Read(done[:]); err != nil {
			t.Fatalf("waiting for helper %q completion: %v", role, err)
		}
		if done[0] != 'D' {
			t.Fatalf("helper %q reported %q, want done", role, done[0])
		}
	}
}

func lockReleaseParent() error {
	exe := os.Getenv("RUSH_LOCK_RELEASE_TEST_EXE")
	child := exec.CommandContext(context.Background(), exe, "-test.run=^TestLockReleaseCLI$", "--", "child")
	child.Env = lockReleaseSetEnv(os.Environ(), lockReleaseMode, "child")
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		return fmt.Errorf("start child helper: %w", err)
	}
	childDone := make(chan error, 1)
	go func() { childDone <- child.Wait() }()
	waited := false
	defer func() {
		if !waited {
			_ = child.Process.Kill()
			select {
			case <-childDone:
			case <-time.After(2 * time.Second):
			}
		}
	}()

	if err := lockReleaseHandshake('P'); err != nil {
		return err
	}
	select {
	case err := <-childDone:
		waited = true
		if err != nil {
			return fmt.Errorf("child helper: %w", err)
		}
		return nil
	case <-time.After(8 * time.Second):
		return fmt.Errorf("timed out waiting for child helper")
	}
}

func lockReleaseHandshake(role byte) error {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(context.Background(), "tcp", os.Getenv("RUSH_LOCK_RELEASE_TEST_ADDR"))
	if err != nil {
		return fmt.Errorf("connect helper socket: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte{role}); err != nil {
		return fmt.Errorf("announce helper: %w", err)
	}
	var goSignal [1]byte
	if _, err := conn.Read(goSignal[:]); err != nil {
		return fmt.Errorf("wait for release handshake: %w", err)
	}
	if goSignal[0] != 'G' {
		return fmt.Errorf("unexpected release handshake %q", goSignal[0])
	}
	if _, err := conn.Write([]byte{'D'}); err != nil {
		return fmt.Errorf("report helper completion: %w", err)
	}
	return nil
}

func lockReleaseSetEnv(env []string, key, value string) []string {
	prefix := key + "="
	updated := false
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if i := strings.IndexByte(entry, '='); i >= 0 && strings.EqualFold(entry[:i], key) {
			if !updated {
				out = append(out, prefix+value)
				updated = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !updated {
		out = append(out, prefix+value)
	}
	return out
}
