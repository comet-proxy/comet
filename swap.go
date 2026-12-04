package main

// comet swap: zero-downtime upgrade with two systemd instances.
//
// comet@a and comet@b (deploy/comet@.service) share comet.socket. Normally one
// runs. swap starts the idle one, which runs the binary now on disk; systemd's
// start returns only after the new process reports READY=1 (Type=notify), and
// fails if it exits. Then it stops the old one without waiting: the old
// process stops accepting, retires its keep-alive connections and finishes
// its in-flight streams (COMET_DRAIN_IDLE, COMET_DRAIN_TIMEOUT) while the new
// one already serves every new connection. Nothing is refused or cut.
//
// The live instance alternates between a and b. Boot starts whichever is
// enabled; the socket's Service= (comet@a) is only used for activation when
// neither runs.

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func runSwap(args []string) error {
	fs := flag.NewFlagSet("swap", flag.ContinueOnError)
	unit := fs.String("unit", "comet", "template unit name (<unit>@a.service, <unit>@b.service)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl not found: swap needs systemd and deploy/comet@.service")
	}
	a, b := *unit+"@a.service", *unit+"@b.service"
	sa, sb := unitState(a), unitState(b)
	var from, to string
	switch {
	case sa == "active" && sb == "active":
		return fmt.Errorf("both %s and %s are running; stop one first", a, b)
	case sa == "active":
		from, to = a, b
	case sb == "active":
		from, to = b, a
	default:
		return fmt.Errorf("neither %s (%s) nor %s (%s) is running; start one: systemctl enable --now %s", a, sa, b, sb, a)
	}
	if st := unitState(to); st == "deactivating" {
		return fmt.Errorf("%s is still draining from the last swap; retry once it has stopped (systemctl status %s)", to, to)
	}
	fmt.Printf("starting %s\n", to)
	failed := func(why string) error {
		// Restart=always would keep retrying it and later run it beside the old one
		_ = systemctl("stop", "--no-block", to)
		return fmt.Errorf("%s did not start (%s); %s keeps serving (journalctl -u %s)", to, why, from, to)
	}
	if err := systemctl("start", to); err != nil {
		return failed(err.Error())
	}
	if st := unitState(to); st != "active" {
		return failed("state " + st)
	}
	if err := systemctl("stop", "--no-block", from); err != nil {
		return fmt.Errorf("stopping %s: %w", from, err)
	}
	fmt.Printf("%s is serving; %s is finishing its in-flight requests and will exit\n", to, from)
	return nil
}

func unitState(u string) string {
	out, _ := exec.Command("systemctl", "is-active", u).Output()
	return strings.TrimSpace(string(out))
}

func systemctl(args ...string) error {
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
