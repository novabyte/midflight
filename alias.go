// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"slices"
	"strings"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// An aliasUse is a use of an old key of a var (see Alias): in a file, in
// the environment or on the command line.
type aliasUse struct {
	entry  string // of Status.DeprecatedKeys
	key    string // the key of the var
	old    string // the old name used: the old key, $NAME or -name
	use    string // the name to use instead
	origin string // where: path:line:column, $NAME or -name
}

// fileAliasUse returns the use of the old key alias of the var key, at
// the position pos of the file at path.
func fileAliasUse(path string, pos yamltext.Position, alias, key string) aliasUse {
	return aliasUse{entry: path + ": " + quote(alias) + " (use " + quote(key) + ")", key: key, old: alias, use: key,
		origin: positionOrigin(path, pos)}
}

// envAliasUse returns the use of the environment variable env of an old
// key of the var b, whose own variable is b.env.
func envAliasUse(b *base, env string) aliasUse {
	return aliasUse{entry: "$" + env + " (use $" + b.env + ")", key: b.key, old: "$" + env, use: "$" + b.env, origin: "$" + env}
}

// flagAliasUse returns the use of the flag of the old key alias of the
// var key.
func flagAliasUse(alias, key string) aliasUse {
	return aliasUse{entry: "-" + alias + " (use -" + key + ")", key: key, old: "-" + alias, use: "-" + key, origin: "-" + alias}
}

// recordDeprecated records uses, the uses of old keys found by a
// successful read of the sources (see Alias). It returns those whose entry
// the previous successful read did not list, for the Warn records, so that
// a use that stays is logged once. Set.mu must be held.
func (st *sourceStatus) recordDeprecated(uses []aliasUse) []aliasUse {
	slices.SortStableFunc(uses, func(a, b aliasUse) int { return strings.Compare(a.entry, b.entry) })
	uses = slices.CompactFunc(uses, func(a, b aliasUse) bool { return a.entry == b.entry })
	var entries []string
	var fresh []aliasUse
	for _, u := range uses {
		if _, found := slices.BinarySearch(st.deprecated, u.entry); !found {
			fresh = append(fresh, u)
		}
		entries = append(entries, u.entry)
	}
	st.deprecated = entries
	return fresh
}

// warnDeprecated logs at Warn each use of an old key in uses (see Alias).
func (s *Set) warnDeprecated(uses []aliasUse) {
	if len(uses) == 0 || !s.logger().Enabled(context.Background(), slog.LevelWarn) {
		return
	}
	for _, u := range uses {
		s.logger().Warn("midflight: deprecated key", "key", u.key, "old", u.old, "use", u.use, "origin", u.origin)
	}
}

// An envRead is the text of the environment for a var (see Set.envText).
type envRead struct {
	text   string
	origin string     // $NAME
	ok     bool       // the environment gives a value
	uses   []aliasUse // of the variables of old keys (see Alias)
}

// envText returns the text that the environment gives the var b, from the
// first one set of its variable NAME, the file that NAME_FILE names (see
// EnvFile) and the variables of its old keys (see Alias), with the uses of
// the old keys whose variable is set. An empty variable or file gives
// nothing, as if it were not set, and so does one whose text is null (see
// base.nullText). It fails, with an *Error, if the file cannot be read or
// if NAME and NAME_FILE are both set.
func (s *Set) envText(ctx context.Context, b *base) (envRead, error) {
	var r envRead
	if text, ok := s.getenv(b.env); ok && text != "" && !b.nullText(text) {
		r = envRead{text: text, origin: "$" + b.env, ok: true}
	}
	if b.envFile {
		if path, ok := s.getenv(b.env + "_FILE"); ok && path != "" {
			origin := "$" + b.env + "_FILE"
			if r.ok {
				return r, newError(b.key, SourceEnv, origin, errors.New("$"+b.env+" is set too; set only one of them"))
			}
			text, err := readEnvFile(ctx, s.fsys, path, s.fileLimit())
			if err != nil {
				return r, newError(b.key, SourceEnv, origin, err)
			}
			r = envRead{text: text, origin: origin, ok: text != "" && !b.nullText(text)}
		}
	}
	for _, a := range b.aliases {
		if a.env == "" {
			continue
		}
		if text, ok := s.getenv(a.env); ok && text != "" && !b.nullText(text) {
			r.uses = append(r.uses, envAliasUse(b, a.env))
			if !r.ok {
				r.text, r.origin, r.ok = text, "$"+a.env, true
			}
		}
	}
	return r, nil
}

// readEnvFile returns the content of the file at path, named by the
// NAME_FILE variable of a var (see EnvFile), without one trailing newline
// ("\n" or "\r\n"). It reads the file as the first read of the sources
// reads the files of a Set (see readFile), in fsys if not nil, a pipe or
// a device included, but keeps nothing for the next read. Its error names
// the path, never the content, which may be a secret.
func readEnvFile(ctx context.Context, fsys fs.FS, path string, limit int64) (string, error) {
	state := fileState{File: File{Path: path}}
	data, err := readFile(ctx, fsys, &state, limit, true)
	if err != nil {
		if e, ok := err.(*Error); ok {
			err = e.Err
		}
		if _, ok := errors.AsType[*fs.PathError](err); !ok { // name the file, as an error of the system does
			err = &messageError{path + ": " + err.Error(), err}
		}
		return "", err
	}
	text := string(data)
	if t, ok := strings.CutSuffix(text, "\n"); ok {
		text = strings.TrimSuffix(t, "\r")
	}
	return text, nil
}
