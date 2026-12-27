package spinup

import (
	"fmt"
	"sort"
	"strings"
)

// lockListVar is the setting the refusals name. internal/spinup reads no
// environment; the composition root hands it the raw value.
const lockListVar = "PURSER_OWNER_ONLY_HOSTS"

// LockList is the set of hostnames Purser will only ever keep owner-only
// (SERV-509).
//
// The zero value, and every value parsed from an unset, blank or malformed
// setting, is **unusable**: it locks nothing by name and permits nothing but
// AccessSelf. Losing the list must never unlock a hostname, so "no list" cannot
// mean "nothing is locked". A malformed entry discards the whole list for the
// same reason: a typo in one name is not a licence to trust the others and open
// that one.
type LockList struct {
	hosts map[string]bool
	err   error
}

// ParseLockList reads a comma-separated list of hostnames. It never fails:
// Purser starts whatever the setting contains, and the trouble is reported by
// Err and by every action it forbids.
func ParseLockList(raw string) LockList {
	if strings.TrimSpace(raw) == "" {
		return LockList{}
	}
	hosts := map[string]bool{}
	for _, entry := range strings.Split(raw, ",") {
		host := normalizeHostname(entry)
		if err := validHostname(host); err != nil {
			return LockList{err: fmt.Errorf("%w: %s is malformed: entry %q is not a hostname (want hostnames separated by commas)",
				ErrUnavailable, lockListVar, strings.TrimSpace(entry))}
		}
		hosts[host] = true
	}
	return LockList{hosts: hosts}
}

// Hostname normalizes and validates one hostname as the lock list reads its own
// entries, so a name typed on a command line cannot miss the lock over case or a
// trailing dot.
func Hostname(raw string) (string, error) {
	host := normalizeHostname(raw)
	if err := validHostname(host); err != nil {
		return "", err
	}
	return host, nil
}

// Err reports why the list is unusable, or nil. It wraps ErrUnavailable: what
// needs fixing is Purser's own configuration.
func (l LockList) Err() error {
	if l.err != nil {
		return l.err
	}
	if len(l.hosts) == 0 {
		return fmt.Errorf("%w: %s is unset or blank", ErrUnavailable, lockListVar)
	}
	return nil
}

// Locked reports whether a usable list names hostname. False from an unusable
// list is not permission; ask Check.
func (l LockList) Locked(hostname string) bool {
	return l.hosts[normalizeHostname(hostname)]
}

// Hosts returns the locked hostnames, sorted. Empty when the list is unusable.
func (l LockList) Hosts() []string {
	out := make([]string, 0, len(l.hosts))
	for h := range l.hosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// Check reports whether hostname may be given this Access shape. AccessSelf is
// always permitted. Anything else needs a usable list that does not name the
// hostname.
//
// The error wraps ErrUnavailable for an unusable list and ErrRefused for a
// locked hostname.
func (l LockList) Check(hostname string, shape AccessShape) error {
	if shape == AccessSelf {
		return nil
	}
	if err := l.Err(); err != nil {
		return fmt.Errorf("%w, so only access %s is possible until it is set correctly", err, AccessSelf)
	}
	if l.Locked(hostname) {
		return fmt.Errorf("%w: %s is named in %s and accepts only access %s, not %s",
			ErrRefused, normalizeHostname(hostname), lockListVar, AccessSelf, shape)
	}
	return nil
}
