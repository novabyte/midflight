// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"cmp"
	"flag"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PrintDefaults writes the help of the settings of s to w, in the layout
// of package flag: first the flags of the FlagSet that are not vars (see
// [WithFlags]), such as that of [WithFilesFlag], then the vars, those
// without a dot in their key first, grouped under headings: the
// innermost section of a [Set.Bind] that holds the var, followed by the
// section's usage tag (see "Config structs" in the package docs), or else
// the first part of its key. The headings follow the order of keys, a
// section right before the sections it holds; a section with a usage tag
// and no var of its own heads the first section it holds. Each var
// shows:
//
//   - its flag (or its key, without WithFlags) and the type of its value,
//     or the name in back quotes in its usage, as in package flag;
//   - its usage and the YAML syntax of lists and mappings, and whether
//     the flag of a list may be repeated;
//   - its environment variable, if any (and NAME_FILE, see [EnvFile]);
//   - its default, unless it is zero or the var is secret, or "required"
//     for a [Required] var;
//   - "dynamic" for a [Dynamic] var, and "secret" for a secret one.
//
// The flags of old keys (see [Alias]) are not listed. The panic of a
// marshaler of a default goes on to the caller. PrintDefaults suits the
// Usage function of the FlagSet:
//
//	flags.Usage = func() {
//		fmt.Fprintf(flags.Output(), "Usage: %s [flags]\n\n", flags.Name())
//		cfg.PrintDefaults(flags.Output())
//	}
//
// which prints, for example:
//
//	  -config file
//	    	read settings from the YAML or JSON file in place of the default files; repeat the flag for more files, later ones taking precedence ($MYAPP_CONFIG: files separated as in PATH; default /etc/myapp/config.yaml)
//
//	server:
//	  -server.hosts list
//	    	allowed hosts (YAML list, e.g. [a, b]; repeat the flag to add items; $MYAPP_SERVER_HOSTS)
//	  -server.port int
//	    	HTTP port ($MYAPP_SERVER_PORT; default 8080)
//	  -server.timeout duration
//	    	request timeout ($MYAPP_SERVER_TIMEOUT; default 5s; dynamic)
func (s *Set) PrintDefaults(w io.Writer) {
	s.mu.Lock()
	entries := slices.Clone(s.entries)
	sections := maps.Clone(s.sections)
	s.mu.Unlock()
	// The heading of each var, then the vars without one first, then the
	// headings in the order of their parts (a.b right after a), each with
	// its vars in key order.
	groups := make(map[entry]string, len(entries))
	for _, e := range entries {
		groups[e] = helpGroup(e.common().key, sections)
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(compareParts(groups[a], groups[b]), cmp.Compare(a.common().key, b.common().key))
	})
	var b strings.Builder
	if s.flags != nil {
		s.flags.VisitAll(func(f *flag.Flag) {
			if slices.ContainsFunc(entries, func(e entry) bool {
				b := e.common()
				return b.key == f.Name || slices.ContainsFunc(b.aliases, func(a aliasKey) bool { return a.key == f.Name })
			}) {
				return // a var, or an old key of one (see Alias)
			}
			name, usage := flag.UnquoteUsage(f)
			var extra []string
			if f.DefValue != "" && f.DefValue != "0" && f.DefValue != "false" {
				extra = append(extra, "default "+f.DefValue)
			}
			writeHelp(&b, "-"+f.Name, name, usage, extra)
		})
	}
	group, blank := "", b.Len() > 0 // blank: a blank line goes before the next section
	written := map[string]bool{}    // the headings written
	for i, e := range entries {
		base := e.common()
		if g := groups[e]; g != "" && g != group {
			if blank {
				b.WriteByte('\n')
			}
			group = g
			// The sections that hold g and have no var of their own, whose
			// usage would be lost otherwise, head it.
			for j := range len(g) {
				if k := g[:j]; g[j] == '.' && !written[k] && sections[k] != "" {
					writeHeading(&b, k, sections[k])
					written[k] = true
				}
			}
			writeHeading(&b, g, sections[g])
			written[g] = true
		} else if i == 0 && blank {
			b.WriteByte('\n')
		}
		blank = true
		typ, def, hint := e.help()
		usage := base.usage
		if name, rest, ok := backQuoted(usage); ok {
			typ, usage = name, rest
		} else if typ == "bool" && s.flags != nil {
			typ = "" // set without a value, as -debug
		}
		var extra []string
		if hint != "" {
			extra = append(extra, hint)
		}
		switch {
		case base.envFile:
			extra = append(extra, "$"+base.env+" or $"+base.env+"_FILE")
		case base.env != "":
			extra = append(extra, "$"+base.env)
		}
		switch {
		case base.mustSet: // its default is never its value after Init (see Required)
			extra = append(extra, "required")
		case def != "":
			extra = append(extra, "default "+def)
		}
		if base.dynamic {
			extra = append(extra, "dynamic")
		}
		if base.secret {
			extra = append(extra, "secret")
		}
		name := base.key
		if s.flags != nil {
			name = "-" + name
		}
		writeHelp(&b, name, typ, usage, extra)
	}
	_, _ = io.WriteString(w, b.String())
}

// writeHeading writes the heading of the section key in the help, with
// its usage if any.
func writeHeading(b *strings.Builder, key, usage string) {
	b.WriteString(key + ":")
	if usage != "" {
		b.WriteString(" " + strings.ReplaceAll(usage, "\n", " "))
	}
	b.WriteByte('\n')
}

// writeHelp writes the help of one flag or var, in the layout of package
// flag, with the extra details in parentheses after its usage.
func writeHelp(b *strings.Builder, name, typ, usage string, extra []string) {
	b.WriteString("  " + name)
	if typ != "" {
		b.WriteString(" " + typ)
	}
	b.WriteString("\n    \t")
	b.WriteString(strings.ReplaceAll(usage, "\n", "\n    \t"))
	if len(extra) > 0 {
		if usage != "" {
			b.WriteByte(' ')
		}
		b.WriteString("(" + strings.Join(extra, "; ") + ")")
	}
	b.WriteByte('\n')
}

// backQuoted returns the first name in back quotes in usage, and usage
// without the quotes, as flag.UnquoteUsage does.
func backQuoted(usage string) (name, rest string, ok bool) {
	start := strings.IndexByte(usage, '`')
	if start < 0 {
		return "", usage, false
	}
	end := strings.IndexByte(usage[start+1:], '`')
	if end < 0 {
		return "", usage, false
	}
	name = usage[start+1 : start+1+end]
	return name, usage[:start] + name + usage[start+1+end+1:], true
}

// help returns the type name of the var for its help, its default as
// text ("" if it is zero or the var is secret), and the hint of its
// syntax (see syntaxHint). The panic of a marshaler of the default goes
// on to the caller.
func (v *Var[T]) help() (typ, def, hint string) {
	t := v.valueType()
	hint = syntaxHintFor(t, v.set.flags != nil)
	dv := reflect.ValueOf(&v.def).Elem()
	if v.typ != nil { // the value in the interface
		if dv = dv.Elem(); !dv.IsValid() {
			dv = reflect.Zero(t)
		}
	}
	if !v.secret && (!dv.IsZero() || hasMethods(t) && t != keyValuesType) { // text types name their zero value
		def = formatText(v.def, v.isText, v.set.yamlOptions())
		if t.Kind() == reflect.String {
			def = strconv.Quote(def)
		}
	}
	return typeName(t), def, hint
}

// typeName returns the name of the type t in help: duration, int, uint,
// float, bool, string, list, mapping, base64 (bytes), key=value
// (KeyValues), the lower-case name of a type read from text (level for
// slog.Level), or value.
func typeName(t reflect.Type) string {
	t = unwrapType(t) // a Redacted has the name of the type it holds
	switch {
	case t == reflect.TypeFor[time.Duration]():
		return "duration"
	case t == keyValuesType:
		return "key=value"
	case hasMethods(t):
		if t.Name() != "" {
			return strings.ToLower(t.Name())
		}
		return "text"
	}
	switch t.Kind() {
	case reflect.Bool:
		return "bool"
	case reflect.String:
		return "string"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "int"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return "uint"
	case reflect.Float32, reflect.Float64:
		return "float"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "base64"
		}
		return "list"
	case reflect.Map, reflect.Struct:
		return "mapping"
	}
	return "value"
}

// helpGroup returns the heading of the var key in the help: the key of
// the innermost section of a Bind that holds it, in sections, or else the
// first part of the key, or "" for a key without a dot.
func helpGroup(key string, sections map[string]string) string {
	for k := key; ; {
		i := strings.LastIndexByte(k, '.')
		if i < 0 {
			break
		}
		k = k[:i]
		if _, ok := sections[k]; ok {
			return k
		}
	}
	first, _, _ := strings.Cut(key, ".")
	if first == key {
		return ""
	}
	return first
}

// compareParts orders the keys a and b by their parts, so that a key comes
// right before the keys under it: "a" < "a.b" < "a-b".
func compareParts(a, b string) int {
	for {
		pa, ra, moreA := strings.Cut(a, ".")
		pb, rb, moreB := strings.Cut(b, ".")
		if c := cmp.Compare(pa, pb); c != 0 {
			return c
		}
		if !moreA || !moreB {
			return compareBool(moreA, moreB)
		}
		a, b = ra, rb
	}
}

// compareBool orders false before true.
func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}
