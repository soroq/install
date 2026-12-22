package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// A `flutter pub` command that stops making progress never returns by itself: pub sets no limit on a
// connection that was accepted and then went silent (a dropping VPN or a poor network), so `soroq init`
// used to wait for ever and print nothing. Every attempt is bounded, and a second one is made; packages
// the first one finished downloading are in the pub cache, so a slow network still gets further.
var (
	pubAttemptTimeout = 5 * time.Minute
	pubAttempts       = 2
)

// runFlutterPub runs `flutter pub <args>` in dir. The output goes to stream as it comes, or, when stream
// is nil, is captured and printed only on failure. Only an attempt that ran out of time is repeated: a pub error is an answer.
func runFlutterPub(flutterBin, dir string, stream io.Writer, args ...string) error {
	name := "flutter pub " + strings.Join(args, " ")
	// The child has its own process group, so Ctrl-C reaches only this process; pass it on.
	interruptible, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(interruptible, pubAttemptTimeout)
		cmd := exec.CommandContext(ctx, flutterBin, append([]string{"pub"}, args...)...)
		cmd.Dir = dir
		var captured bytes.Buffer
		cmd.Stdout, cmd.Stderr = &captured, &captured
		if stream != nil {
			cmd.Stdout, cmd.Stderr = stream, stream
		}
		// flutter starts dart, which starts another dart: all of them have to go, or the ones left
		// keep the project locked and the output pipe open.
		killProcessTreeOnCancel(cmd)
		cmd.WaitDelay = 5 * time.Second
		err := cmd.Run()
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil {
			return nil
		}
		if interruptible.Err() != nil {
			return fmt.Errorf("%s was interrupted", name)
		}
		if timedOut && attempt < pubAttempts {
			fmt.Fprintf(os.Stderr, "%s did not finish in %s; trying once more\n", name, pubAttemptTimeout)
			continue
		}
		if trimmed := strings.TrimSpace(captured.String()); trimmed != "" {
			fmt.Fprintln(os.Stderr, trimmed)
		}
		if timedOut {
			return fmt.Errorf("%s did not finish in %s (%d attempts): the connection to pub.dev is not answering; "+
				"check the network or VPN and run the command again", name, pubAttemptTimeout, pubAttempts)
		}
		return fmt.Errorf("%s failed: %w", name, err)
	}
}
