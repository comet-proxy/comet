package main

// comet swap: zero-downtime upgrade with systemd instances that run in pairs.
//
// deploy/comet@.service instances share comet.socket. Two run at once, comet@a
// and comet@b, and either may take a new connection (in practice one takes
// nearly all of them and the other stands by), so when one crashes or hangs
// the other keeps serving while systemd restarts it.
//
// swap starts the other pair (c and d when a/b run, and back), which runs the
// binary now on disk; systemd's start returns only after each new process
// reports READY=1 (Type=notify), and fails if one exits. Then it stops the old
// pair without waiting: those processes stop accepting, retire their
// keep-alive connections and finish their in-flight streams
// (COMET_DRAIN_IDLE, COMET_DRAIN_TIMEOUT) while the new pair already serves
// every new connection. Nothing is refused or cut.
//
// Boot starts the enabled pair, a and b; the socket's Service= (comet@a) is
// only used for activation when none runs.

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

var instancePairs = [2][2]string{{"a", "b"}, {"c", "d"}}

func instanceUnits(unit string, pair [2]string) []string {
	return []string{unit + "@" + pair[0] + ".service", unit + "@" + pair[1] + ".service"}
}

// runningInstances lists the instances of unit that are active.
func runningInstances(unit string) []string {
	var on []string
	for _, p := range instancePairs {
		for _, u := range instanceUnits(unit, p) {
			if unitState(u) == "active" {
				on = append(on, u)
			}
		}
	}
	return on
}

// idle reports a unit state with no process and no pending start: a unit in
// auto-restart is "activating", one draining is "deactivating".
func idle(state string) bool { return state == "inactive" || state == "failed" }

func runSwap(args []string) error {
	fs := flag.NewFlagSet("swap", flag.ContinueOnError)
	unit := fs.String("unit", "comet", "template unit name (<unit>@a.service … <unit>@d.service)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl not found: swap needs systemd and deploy/comet@.service")
	}
	state := map[string]string{}
	var all, serving, busy []string
	for _, p := range instancePairs {
		for _, u := range instanceUnits(*unit, p) {
			st := unitState(u)
			state[u] = st
			all = append(all, u)
			if st == "active" {
				serving = append(serving, u)
			}
			if !idle(st) {
				busy = append(busy, u+" ("+st+")")
			}
		}
	}
	if len(serving) == 0 {
		return fmt.Errorf("no %s@ instance is running; start them: systemctl enable --now %s@a %s@b", *unit, *unit, *unit)
	}
	// the new pair is the one with nothing running, starting, restarting or draining
	var to []string
	for _, p := range instancePairs {
		us := instanceUnits(*unit, p)
		if idle(state[us[0]]) && idle(state[us[1]]) {
			to = us
			break
		}
	}
	if to == nil {
		return fmt.Errorf("no free pair of instances: %s. If an old pair is still draining from the last swap, retry once it has stopped; otherwise stop the stray instances (systemctl stop <unit>) and retry", strings.Join(busy, ", "))
	}
	fmt.Printf("starting %s\n", strings.Join(to, " "))
	failed := func(why string) error {
		// Restart=always would keep retrying them and later run them beside the old pair
		_ = systemctl(append([]string{"stop", "--no-block"}, to...)...)
		return fmt.Errorf("the new instances did not start (%s); %s keep serving (journalctl -u %s)", why, strings.Join(serving, ", "), to[0])
	}
	if err := systemctl(append([]string{"start"}, to...)...); err != nil {
		return failed(err.Error())
	}
	for _, u := range to {
		if st := unitState(u); st != "active" {
			return failed(u + " is " + st)
		}
	}
	// every other instance goes: the serving ones drain, and one crash-looping
	// in auto-restart must not come back beside the new pair
	var old []string
	for _, u := range all {
		if u != to[0] && u != to[1] && !idle(state[u]) {
			old = append(old, u)
		}
	}
	if err := systemctl(append([]string{"stop", "--no-block"}, old...)...); err != nil {
		return fmt.Errorf("stopping %s: %w", strings.Join(old, ", "), err)
	}
	// boot starts the a/b pair (older setups enabled only comet@a)
	_ = exec.Command("systemctl", append([]string{"enable", "--quiet"}, instanceUnits(*unit, instancePairs[0])...)...).Run()
	fmt.Printf("%s are serving; %s are finishing their in-flight requests and will exit\n", strings.Join(to, " and "), strings.Join(old, ", "))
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
