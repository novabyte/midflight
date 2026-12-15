// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"slices"
	"time"
)

// A Status tells whether the values of a Set are up to date with its
// sources, for the health checks of an application. Loaded, LastRead and
// FailingSince are safe to show to clients; Err has the details:
//
//	st := cfg.Status()
//	if st.Err != nil {
//		logger.Warn("config is stale", "since", st.FailingSince, "err", st.Err)
//	}
//
// UnknownEnv, UnknownKeys and DeprecatedKeys are warnings, also logged at
// Warn (see "Status, metrics and logs" in the package docs). They show
// names and keys, never values, and do not change [Status.OK]. Nor does
// Pending, the number of updates waiting to be delivered.
type Status struct {
	// Loaded reports whether the sources have been read successfully: by
	// Init, or by a reload after a failed Init.
	Loaded bool
	// LastRead is when the sources were last read successfully: the
	// files, and at Init also the environment and the flags. Overrides
	// do not change it.
	LastRead time.Time
	// FailingSince is when reading the sources started to fail, if Err is
	// not nil. The vars keep the values of the last successful read.
	FailingSince time.Time
	// Err tells why reading the sources fails: the error of the last Init
	// or Reload, or a file that Watch cannot find or read. It is nil once
	// they succeed again. It leaves out the values of secret vars (see
	// "Secrets" in the package docs), but may name files and keys: log it
	// rather than serving it.
	Err error
	// RestartRequired lists, in key order, the restart-only vars whose
	// sources now give another value than the running one.
	RestartRequired []string
	// UnknownEnv lists, sorted, the environment variables with the prefix
	// of the Set that no var reads, such as a misspelt one, by name only
	// (cut at 100 bytes, each once). It leaves out empty variables and
	// those that Kubernetes sets for its services, and is empty with
	// IgnoreUnknownKeys or WithLookupEnv. It comes from the read of the
	// environment by Init, or by the reads after a failed Init.
	UnknownEnv []string
	// UnknownKeys lists, sorted, the unknown keys of the files that the Set
	// warns about (see "Files" in the package docs), from the last
	// successful read of the files. An entry is the path of a file and the
	// dotted key, quoted and cut as in errors: config.yaml: "db.old_limit".
	// A key in the value of a secret var names only the var, followed by
	// " (redacted)". At most 100 keys are listed per file, then "path: and
	// N more unknown keys".
	UnknownKeys []string
	// DeprecatedKeys lists, sorted and each once, the uses of the old keys
	// of vars (see Alias) found by the last successful read of the sources,
	// as in:
	//
	//	config.yaml: "runtime.min_count" (use "runtime.lua_min_count")
	//	$MYAPP_RUNTIME_MIN_COUNT (use $MYAPP_RUNTIME_LUA_MIN_COUNT)
	//	-runtime.min_count (use -runtime.lua_min_count)
	//
	// Keys in files are quoted and cut as in errors. The uses in the
	// environment and the flags come from the first successful read, as
	// these are read once.
	DeprecatedKeys []string
	// Pending is the number of updates applied and not yet delivered
	// (see "Observing changes" in the package docs), those being
	// delivered included: 0 once every update is delivered. It suits a
	// gauge read when the metrics are collected. A number that stays high
	// means that observers, Set.OnOverride functions, the logger or
	// MetricsHooks.Changed are too slow for the rate of updates. Folded
	// updates count one each, so the number may grow past 1024 while the
	// memory they hold does not.
	Pending int
}

// OK reports whether the sources have been read successfully and do not
// fail.
func (st Status) OK() bool { return st.Loaded && st.Err == nil }

// sourceStatus is the state behind Set.Status. Set.mu must be held to
// read or write it, and Set.updateMu too to change loaded (see Set).
type sourceStatus struct {
	loaded     bool
	lastRead   time.Time
	unknownEnv []string // of the last read of the environment, never changed
	// unknownKeys are the unknown keys of the files of the last
	// successful read that warns about them (see Status.UnknownKeys). The
	// slice is never changed, only replaced.
	unknownKeys []string
	// seenUnknown are, with RejectUnknownKeysOnReload, the identities of
	// every unknown key of the files of the last successful read (see
	// unknownKeys.seen), sorted and each once, past the 100 per file of
	// unknownKeys too: the keys that a reload accepts. Never changed, only
	// replaced.
	seenUnknown []string
	// deprecated are the entries of the uses of old keys of the last
	// successful read (see Status.DeprecatedKeys), never changed, only
	// replaced. startUses are the uses of the environment and the flags,
	// which the first successful read found.
	deprecated []string
	startUses  []aliasUse
	readErr    error // of the last Init or Reload
	readSince  time.Time
	watchErr   error // of the last poll of Watch
	watchSince time.Time
}

// Status returns the status of the sources of s, and the number of updates
// not yet delivered. Only reads of the sources change the status of the
// sources: overrides, flags, the checks of other updates and the panics of
// observers do not.
func (s *Set) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.status
	status := Status{Loaded: st.loaded, LastRead: st.lastRead, UnknownEnv: slices.Clone(st.unknownEnv),
		UnknownKeys: slices.Clone(st.unknownKeys), DeprecatedKeys: slices.Clone(st.deprecated)}
	s.queueMu.Lock() // a leaf, so it may be taken inside mu
	status.Pending = int(s.enqueued - s.delivered)
	s.queueMu.Unlock()
	for _, e := range s.entries {
		if e.head(e.state()).pending {
			status.RestartRequired = append(status.RestartRequired, e.common().key)
		}
	}
	slices.Sort(status.RestartRequired)
	switch {
	case st.readErr != nil && st.watchErr != nil:
		status.Err = errors.Join(st.readErr, st.watchErr)
		status.FailingSince = st.readSince
		if st.watchSince.Before(st.readSince) {
			status.FailingSince = st.watchSince
		}
	case st.readErr != nil:
		status.Err, status.FailingSince = st.readErr, st.readSince
	case st.watchErr != nil:
		status.Err, status.FailingSince = st.watchErr, st.watchSince
	}
	return status
}

// recordRead records the result of an Init or a Reload, and reports
// whether it succeeds after a failed one.
func (s *Set) recordRead(err error) (recovered bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.status
	if err == nil {
		recovered = st.readErr != nil
		st.loaded = true
		st.lastRead = now
		st.readErr, st.readSince = nil, time.Time{}
		return recovered
	}
	if st.readErr == nil {
		st.readSince = now
	}
	st.readErr = err
	return false
}

// recordWatch records the file problems found by a poll of Watch, or nil
// if there are none, and reports whether there are none after a poll that
// found some.
func (s *Set) recordWatch(err error) (recovered bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.status
	if err == nil {
		recovered = st.watchErr != nil
		st.watchErr, st.watchSince = nil, time.Time{}
		return recovered
	}
	if st.watchErr == nil {
		st.watchSince = now
	}
	st.watchErr = err
	return false
}

// recordUnknownKeys records the unknown keys of the files of a successful
// read. It returns the errors of those that the previous successful read
// did not find, for the Warn records, so that a key that stays in a file
// is logged once (see WithUnknownKeys). If track, it also records the
// identities of all of them (see seenUnknown). Set.mu must be held.
func (st *sourceStatus) recordUnknownKeys(files []*unknownKeys, track bool) []*Error {
	entries, errs := listUnknownKeys(files)
	var fresh []*Error
	for i, entry := range entries {
		if _, found := slices.BinarySearch(st.unknownKeys, entry); !found {
			fresh = append(fresh, errs[i])
		}
	}
	st.unknownKeys = entries
	if len(entries) == 0 {
		st.unknownKeys = nil
	}
	if track {
		var seen []string
		for _, u := range files {
			seen = append(seen, u.seen...)
		}
		slices.Sort(seen)
		st.seenUnknown = slices.Compact(seen)
	}
	return fresh
}
