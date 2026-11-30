package doctor

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestExecLiveTimeoutKillsDescendant(t *testing.T) {
	const role = "IRIS_DOCTOR_TEST_PROCESS_ROLE"
	const address = "IRIS_DOCTOR_TEST_PROCESS_ADDRESS"
	switch os.Getenv(role) {
	case "launcher":
		cmd := exec.Command(os.Args[0], os.Args[1:]...)
		cmd.Env = append(os.Environ(), role+"=descendant")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return
	case "descendant":
		conn, err := net.DialTimeout("tcp4", os.Getenv(address), 15*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		// Only this descendant owns the socket. Closing the test end lets it
		// exit even if the test fails and the process tree was not killed.
		if _, err := io.Copy(io.Discard, conn); err != nil {
			t.Fatal(err)
		}
		return
	}

	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	// Allow time for the test binary and its child to start under Windows Defender.
	if err := listener.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// The test binary's TestMain creates temporary configuration before these
	// helpers run. Keep those files here so the test removes them after a kill.
	env := append(os.Environ(), role+"=launcher", address+"="+listener.Addr().String(), "TMPDIR="+dir, "TMP="+dir, "TEMP="+dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := execLive(ctx, dir, env, exe, []string{"-test.run=^" + t.Name() + "$"})
		done <- result{out, err}
		_ = listener.Close()
	}()
	conn, err := listener.Accept()
	if err != nil {
		select {
		case result := <-done:
			t.Fatalf("launcher exited before its child connected: %v, output %q", result.err, result.out)
		default:
			t.Fatalf("descendant did not connect: %v", err)
		}
	}
	defer func() { _ = conn.Close() }()
	// Start the timeout when the child is ready so the check cannot pass by
	// cancelling before the launcher gets a chance to spawn it.
	timer := time.AfterFunc(10*time.Millisecond, cancel)
	defer timer.Stop()
	select {
	case result := <-done:
		if result.err == nil || ctx.Err() == nil {
			t.Fatalf("launcher did not fail on timeout: %v, output %q", result.err, result.out)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("launcher outlived the timeout")
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var received [1]byte
	if n, err := conn.Read(received[:]); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("descendant connection did not close after timeout: read %d bytes, %v", n, err)
	}
}
