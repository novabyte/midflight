// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// A File is a YAML file read by a Set (see [Set.Files]).
type File struct {
	// Path is the path of the file as given, a name in the file system of
	// WithFS if set.
	Path string
	// Optional reports a file that may be missing (see WithOptionalFiles).
	Optional bool
}

// WithFiles returns an Option that makes Init read the YAML files at
// paths, each taking precedence over the files before it. A missing file
// is an error. The files of [WithFilesFlag] replace them (see "Files" in
// the package docs, also for pipes, which Init reads once). WithFiles
// panics if a path is empty.
func WithFiles(paths ...string) Option { return withFiles("WithFiles", paths, false) }

// WithOptionalFiles is like [WithFiles], except that a missing file
// provides no values and is no error. [Watch] reads it once it appears,
// and again if it disappears. It suits a file that a deployment may add,
// such as local overrides of the defaults. WithOptionalFiles panics if a
// path is empty.
func WithOptionalFiles(paths ...string) Option { return withFiles("WithOptionalFiles", paths, true) }

func withFiles(name string, paths []string, optional bool) Option {
	files := make([]File, len(paths))
	for i, path := range paths {
		if path == "" {
			panic("midflight: " + name + " called with an empty path")
		}
		files[i] = File{Path: path, Optional: optional}
	}
	return Option{func(o *options) { o.defaultFiles = append(o.defaultFiles, files...) }}
}

// WithFilesFlag returns an Option that lets the command line and the
// environment name the YAML files that Init reads, in place of those of
// [WithFiles] and [WithOptionalFiles]. These files must exist. With the
// prefix "MYAPP" and the name "config":
//
//	myapp -config /etc/myapp/base.yaml -config /etc/myapp/local.yaml
//	MYAPP_CONFIG=/etc/myapp/base.yaml:/etc/myapp/local.yaml myapp
//
// The flag (with [WithFlags]) may be repeated, later files taking
// precedence. Init reads it once: setting it afterwards returns an error.
// A file may be a pipe, which Init reads once, as for a config generated
// by the shell (see "Files" in the package docs):
//
//	myapp -config /etc/myapp/base.yaml -config <(printf 'log: {level: debug}\n')
//
// The environment variable (with [WithEnvPrefix]) lists files separated
// as in PATH (":" on Unix, ";" on Windows). Files given with the flag
// replace those of the variable. The usage of the flag names the default
// files it replaces.
//
// WithFilesFlag panics if name is not a valid key name (ASCII letters,
// digits, "_" and "-", not starting with "-"). Define and Bind panic for
// a var with the same flag or environment variable.
func WithFilesFlag(name string) Option {
	if name == "" || strings.Contains(name, ".") || validKey(name) != nil {
		panic(fmt.Sprintf("midflight: invalid files flag name %q", name))
	}
	return Option{func(o *options) { o.filesFlag = name }}
}

// WithFS returns an Option that makes the Set read all its files in fsys
// (those of [WithFiles], [WithOptionalFiles], [WithFilesFlag] and
// [EnvFile]) instead of the operating system's, as tests may do:
//
//	fsys := fstest.MapFS{"config.yaml": {Data: []byte("server: {port: 9090}\n")}}
//	cfg := midflight.New(midflight.WithFS(fsys), midflight.WithFiles("config.yaml"))
//
// The paths are then names that [fs.ValidPath] accepts: os.DirFS("/")
// has "/etc/app.yaml" as "etc/app.yaml". An invalid name is an error of
// every read, even for an optional file. An optional file is missing when
// fsys returns an error that wraps [fs.ErrNotExist]. The files are
// otherwise read and limited as usual (see "Files" in the package docs).
//
// [Watch] polls the files with [fs.Stat]. A file system that does not
// return the FileInfos of the operating system, as [os.DirFS] does, gives
// files no identity: Watch sees a change of size, modification time or
// mode as a file changed in place.
//
// A nil fsys is the operating system. fsys must be safe for concurrent
// use, and a panic in it is not recovered.
func WithFS(fsys fs.FS) Option { return Option{func(o *options) { o.fsys = fsys }} }

// filesFlagUsage returns the usage of the flag of WithFilesFlag, before
// the notes in parentheses, given the files of WithFiles and
// WithOptionalFiles, which the flag replaces.
func filesFlagUsage(defaults []File) string {
	usage := "read settings from the YAML `file`"
	if len(defaults) > 0 {
		usage += " in place of the default files"
	}
	return usage + "; repeat the flag for more files, later ones taking precedence"
}

// defaultFilesText returns the files of WithFiles and WithOptionalFiles
// for the usage of the flag of WithFilesFlag, each optional one marked
// as such.
func defaultFilesText(files []File) string {
	var b strings.Builder
	for i, f := range files {
		if i > 0 {
			b.WriteString(", ")
		}
		if f.Optional {
			b.WriteString("optional ")
		}
		b.WriteString(f.Path)
	}
	return b.String()
}

// errFilesFlag is the error of the flag of WithFilesFlag set after Init.
var errFilesFlag = errors.New("flags are read once, by Init, which fixes the files read")

// Files returns the files that Init reads, in increasing order of
// precedence, or nil if there are none: those given with the flag of
// [WithFilesFlag], else those its environment variable lists (empty
// entries skipped), else those of [WithFiles] and [WithOptionalFiles].
// Before Init, it tells which files Init will read once the flags are
// parsed; afterwards, which files Init read.
func (s *Set) Files() []File {
	s.mu.Lock()
	if s.loaded {
		defer s.mu.Unlock()
		if len(s.files) == 0 {
			return nil
		}
		files := make([]File, len(s.files))
		for i, f := range s.files {
			files[i] = f.File
		}
		return files
	}
	flagFiles := slices.Clone(s.flagFiles)
	s.mu.Unlock()
	var files []File
	for _, path := range flagFiles {
		files = append(files, File{Path: path})
	}
	if len(files) == 0 && s.filesEnv != "" {
		list, _ := s.getenv(s.filesEnv)
		for _, path := range filepath.SplitList(list) {
			if path != "" {
				files = append(files, File{Path: path})
			}
		}
	}
	if len(files) == 0 {
		files = slices.Clone(s.defaultFiles)
	}
	return files
}

// fileState is a file read by a Set, with info, the FileInfo of the
// version last read by a read of the sources that could read every file
// (see Set.reload), or nil if the file could not be read or is a missing
// optional file. Watch compares info to find changes and replacements (see
// sameVersion and sameIdentity).
//
// A file that is not regular, such as a pipe, is read once (see
// readOnce): once it is open, once is set, and data and readErr hold what
// its only read gives, its content or its error, which every later read
// gives instead of reading the file again; Watch no longer polls it.
// pending holds the read that a first read of the sources left once its
// context was done, which may be of such a file, so that the next read
// waits for it rather than open the file again (see readFile).
type fileState struct {
	File
	info    os.FileInfo
	once    bool
	data    []byte
	readErr error
	pending *fileRead
}

// readFile reads the file of state, of at most limit bytes (any size if
// limit <= 0), in fsys if not nil, and records the version read in
// state.info. It reads a regular file, or, if pipes, a file that is read
// once (see readOnce), whose outcome it records in state too. It fails if
// a regular file changes while being read. A missing optional file gives
// no data. A file that has been read once gives the same data, or the same
// error, again, without reading it.
//
// If ctx is done, readFile returns ctx.Err() at once and records nothing,
// even during a read that hangs, as on a stalled network file system or a
// pipe whose writer stalls. For that, a ctx that can be done costs a
// goroutine (see fileRead), which closes the file when its read returns.
// If pipes, the read may be of a file read once, so readFile records it in
// state.pending, and the next call waits for it (until its own ctx is
// done) and takes its outcome if the file is read once, rather than open
// the file again and race the read for its content; a regular file is
// then read again. So a file read once is opened once, and every read
// gets what that one read gives.
func readFile(ctx context.Context, fsys fs.FS, state *fileState, limit int64, pipes bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r := state.pending; r != nil {
		select {
		case <-r.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		state.pending = nil
		if r.state.once {
			state.info, state.once, state.data, state.readErr = r.state.info, true, r.state.data, r.state.readErr
		}
	}
	if state.once {
		return state.data, state.readErr
	}
	if ctx.Done() == nil {
		return readFileNow(ctx, fsys, state, limit, pipes)
	}
	r := &fileRead{ctx: ctx, fsys: fsys, state: *state, limit: limit, pipes: pipes, done: make(chan struct{})}
	go r.run()
	select {
	case <-r.done:
		state.info, state.once, state.data, state.readErr = r.state.info, r.state.once, r.state.data, r.state.readErr
		return r.data, r.err
	case <-ctx.Done():
		if pipes {
			state.pending = r
		}
		return nil, ctx.Err()
	}
}

// A fileRead is a read of a file by readFile in a goroutine of its own,
// which may outlive the call, so it reads into a copy of the state of the
// file. Once the call has returned, the read goes on: a later read of a
// file read once takes its outcome (see readFile). Without a size limit,
// the read of a file read once stops when ctx is done, so that an
// abandoned read of an endless device, such as /dev/zero, ends; its
// outcome is then errReadStopped. A read that waits for the writer of a
// named pipe stops when ctx is done, with the pipe not read (see
// waitWriter), so the next read opens it again.
type fileRead struct {
	ctx   context.Context
	fsys  fs.FS
	state fileState
	limit int64
	pipes bool
	data  []byte
	err   error
	done  chan struct{} // closed once data, err and state are set
}

// run reads the file, then closes r.done.
func (r *fileRead) run() {
	defer close(r.done)
	r.data, r.err = readFileNow(r.ctx, r.fsys, &r.state, r.limit, r.pipes)
}

// readFileNow is readFile without cancellation, except that the read of a
// file read once with no size limit stops when ctx is done (see
// fileRead).
func readFileNow(ctx context.Context, fsys fs.FS, state *fileState, limit int64, pipes bool) ([]byte, error) {
	state.info = nil
	data, err := readPath(ctx, fsys, state, limit, pipes)
	if err != nil && state.Optional && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// readPath is readFile, missing optional files aside. Once a file read
// once is open, and a named pipe has a writer, it records in state
// whatever its read gives (see readOnceFile).
func readPath(ctx context.Context, fsys fs.FS, state *fileState, limit int64, pipes bool) ([]byte, error) {
	pipes = pipes && fsys == nil // a file system of WithFS may open a named pipe in blocking mode
	// Check the file before opening it, as an fs.FS may block opening a
	// named pipe until a writer opens it too.
	info, err := stat(fsys, state.Path)
	if err != nil {
		return nil, pathError(state.Path, err)
	}
	if err = checkFile(state.Path, info, limit, pipes); err != nil {
		return nil, err
	}
	f, err := open(fsys, state.Path)
	if err != nil {
		return nil, pathError(state.Path, err)
	}
	if info, err = f.Stat(); err != nil { // the path may name another file by now
		f.Close()
		return nil, pathError(state.Path, err)
	}
	if err = checkFile(state.Path, info, limit, pipes); err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() { // checkFile accepted it: it is read once
		return readOnceFile(ctx, f.(*os.File), state, limit)
	}
	defer f.Close()
	var r io.Reader = f
	if limit > 0 {
		r = io.LimitReader(r, limit+1)
	}
	data, err := readAll(r, state.Path, limit)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, pathError(state.Path, err)
	}
	if !sameFile(fsys, info, after) {
		return nil, newError("", SourceFile, state.Path, errors.New("file changed while being read"))
	}
	state.info = info
	return data, nil
}

// readOnceFile reads f, the open file of state, which is read once (see
// readOnce), of at most limit bytes (any size if limit <= 0), and closes
// it. A named pipe that no writer has opened yet is read once a writer
// opens it (see waitWriter). If ctx is done first, readOnceFile returns
// ctx.Err() and records nothing, so the next read opens the pipe again.
// Otherwise it records in state that the file is read once and what its
// read gives. Without a limit, the read stops with errReadStopped once
// ctx is done (see fileRead).
func readOnceFile(ctx context.Context, f *os.File, state *fileState, limit int64) ([]byte, error) {
	f, head, err := waitWriter(ctx, f, state.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, pathError(state.Path, err)
	}
	state.info, state.once = info, true
	data, err := readOnceData(ctx, f, head, state.Path, limit)
	state.data, state.readErr = data, err
	return data, err
}

// readOnceData reads head, then f, a file read once at path (see
// readOnce), of at most limit bytes in all (any size if limit <= 0).
// Without a limit, it stops with errReadStopped once ctx is done (see
// fileRead).
func readOnceData(ctx context.Context, f *os.File, head []byte, path string, limit int64) ([]byte, error) {
	if err := blockingReads(f); err != nil {
		return nil, pathError(path, err)
	}
	var r io.Reader = f
	if limit <= 0 && ctx.Done() != nil {
		r = ctxReader{ctx, f}
	}
	if len(head) > 0 {
		r = io.MultiReader(bytes.NewReader(head), r)
	}
	if limit > 0 {
		r = io.LimitReader(r, limit+1)
	}
	return readAll(r, path, limit)
}

// readAll reads r, the content of the file at path, which fails if it
// holds more than limit bytes (if limit > 0).
func readAll(r io.Reader, path string, limit int64) ([]byte, error) {
	data, err := io.ReadAll(r)
	switch {
	case err == errReadStopped: // its message has no path
		return nil, newError("", SourceFile, path, err)
	case err != nil:
		return nil, pathError(path, err)
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, newError("", SourceFile, path, fmt.Errorf("file larger than %d bytes", limit))
	}
	return data, nil
}

// ctxReader reads from r until ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

// Read reads from c.r, or returns errReadStopped once c.ctx is done.
func (c ctxReader) Read(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, errReadStopped
	}
	return c.r.Read(p)
}

// errReadStopped is the error of the only read of a file read once with
// no size limit, stopped when the Init or Reload that made it stopped
// (see fileRead). The file cannot be read again.
var errReadStopped = errors.New("read stopped by a cancelled Init or Reload, and a pipe or device is read once: restart to read it")

// readOnce reports whether a file of mode m is read once rather than as a
// regular file: a named pipe, as for -config <(...), or a character
// device, such as /dev/stdin on a terminal or /dev/null. Reading it again
// would not give the same content, if any.
func readOnce(m fs.FileMode) bool { return m&(fs.ModeNamedPipe|fs.ModeCharDevice) != 0 }

// errInvalidName is the error of the path of a file that is not a valid
// name in the file system of WithFS.
var errInvalidName = &messageError{
	"not a valid name in the file system of WithFS: names are unrooted and slash-separated (see fs.ValidPath)",
	fs.ErrInvalid,
}

// stat returns the FileInfo of the file at path: in fsys if not nil (see
// WithFS), where a path that is not a valid name is an error, or else in
// the files of the operating system.
func stat(fsys fs.FS, path string) (os.FileInfo, error) {
	if fsys == nil {
		return os.Stat(path)
	}
	if !fs.ValidPath(path) {
		return nil, &fs.PathError{Op: "stat", Path: path, Err: errInvalidName}
	}
	return fs.Stat(fsys, path)
}

// open opens the file at path for reading: in fsys if not nil (see
// WithFS), or else with openFile.
func open(fsys fs.FS, path string) (fs.File, error) {
	if fsys != nil {
		return fsys.Open(path)
	}
	f, err := openFile(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// checkFile returns an error unless info describes a regular file of at
// most limit bytes or, if pipes, a file read once (see readOnce), whose
// size is checked as it is read.
func checkFile(path string, info os.FileInfo, limit int64, pipes bool) error {
	switch m := info.Mode(); {
	case pipes && readOnce(m):
		return nil
	case !m.IsRegular():
		return newError("", SourceFile, path, errors.New("not a regular file"))
	}
	if limit > 0 && info.Size() > limit {
		return newError("", SourceFile, path, fmt.Errorf("file larger than %d bytes", limit))
	}
	return nil
}

// A fileReport is what a read of a file finds besides its values: its
// unknown keys, if the read warns about them (nil otherwise, see
// options.unknownRead), and the uses of the old keys of vars (see Alias).
type fileReport struct {
	unknown *unknownKeys
	uses    []aliasUse
}

// decodeFile decodes the YAML document in data, read from path, into vals
// and returns what else it finds (see fileReport). mode tells how to treat
// unknown keys (see options.unknownRead). For a Set with secret vars, it
// first fails on the aliases that copy a secret (see checkSecretAliases).
// It then fails on the merge keys of data (see isMergeKey), wherever they
// are, so that their keys are never left out unnoticed, as an unknown key
// "<<" that a policy ignores or warns about would be.
func (s *Set) decodeFile(path string, data []byte, vals []staged, mode unknownRead) (fileReport, error) {
	if s.secrets && bytes.IndexByte(data, '&') >= 0 {
		if err := s.checkSecretAliases(path, data); err != nil {
			return fileReport{}, err
		}
	}
	if bytes.Contains(data, []byte("<<")) {
		if err := checkMergeKeys(path, data); err != nil {
			return fileReport{}, err
		}
	}
	// The walker stays on the stack: only the unknown keys, allocated
	// if mode.warn alone, are given to the decoder.
	w := walker{s: s, path: path, vals: vals}
	if mode.warn {
		w.unknown = &unknownKeys{path: path, mode: mode}
		w.dec = yamltext.NewDecoder(bytes.NewBuffer(data), s.yamlOptions(), yaml.ReportUnknownKeys(w.unknown.field))
	} else {
		w.dec = yamltext.NewDecoder(bytes.NewBuffer(data), s.yamlOptions())
	}
	if s.aliases {
		w.given = make([]bool, len(vals))
	}
	err := w.document()
	if u := w.unknown; u != nil && u.refused.len() > 0 {
		u.refused.add(err)
		err = u.refused.err()
	}
	return fileReport{unknown: w.unknown, uses: w.uses}, err
}

// document reads the YAML document of the file of w.
func (w *walker) document() error {
	dec, path := w.dec, w.path
	tok, err := dec.PeekToken()
	if err == io.EOF {
		return nil // no document
	}
	if err != nil {
		return yamlError(path, nil, err)
	}
	switch tok.Kind() {
	case yamltext.KindNull:
		_, err = dec.ReadToken()
	case yamltext.KindBeginMapping:
		err = w.mapping(&w.s.root, "")
		w.useOldKeys()
	default:
		return fileError(path, dec.PeekPosition(), "", errors.New("the top-level value must be a mapping"))
	}
	if err == nil {
		if _, err = dec.PeekToken(); err == nil {
			w.errs.add(fileError(path, dec.PeekPosition(), "", errors.New("a file must hold a single YAML document")))
			return w.errs.err()
		} else if err == io.EOF {
			err = nil
		}
	}
	if err != nil && err != errStop {
		w.errs.add(yamlError(path, nil, err))
	}
	return w.errs.err()
}

// errStop stops a walker after an error it has collected.
var errStop = errors.New("stop")

// A walker reads the values of a YAML file by following the tree of keys.
// It stops at the first YAML error, after which the decoder cannot go on,
// and collects the other errors. A read that warns about unknown keys
// collects them in unknown (nil otherwise). For old keys (see Alias),
// given records the vars whose key the file gives (nil if the Set has no
// old keys), old the values read at old keys (see useOldKeys), and uses
// the old keys found.
type walker struct {
	s       *Set
	path    string
	dec     *yamltext.Decoder
	vals    []staged
	errs    errorList
	unknown *unknownKeys
	given   []bool
	old     []oldValue
	uses    []aliasUse
}

// An oldValue is the value of a var read at one of its old keys (see
// Alias), with the var.
type oldValue struct {
	e  entry
	st staged
}

// mapping reads a YAML mapping whose keys are the children of n, at the
// given key prefix.
func (w *walker) mapping(n *node, prefix string) error {
	if _, err := w.dec.ReadToken(); err != nil { // {
		return err
	}
	for w.dec.PeekKind() != yamltext.KindEndMapping {
		tok, err := w.dec.ReadToken()
		if err != nil {
			return err
		}
		pos := w.dec.TokenPosition()
		switch k := tok.Kind(); k {
		case yamltext.KindBeginMapping, yamltext.KindBeginSequence:
			w.errs.add(w.errorf(pos, "", "a mapping key must be a scalar"))
			return errStop
		case yamltext.KindString:
		default:
			// 404: and "404": would name the same key.
			if k == yamltext.KindNull {
				w.errs.add(w.errorf(pos, "", "a null mapping key is not a string; quote it if it is a name"))
			} else {
				kind := "number"
				if k != yamltext.KindNumber {
					kind = "boolean"
				}
				w.errs.add(w.errorf(pos, "", "the mapping key %s is a %s, not a string; quote it if it is a name", truncate(tok.String()), kind))
			}
			if err = w.dec.SkipValue(); err != nil {
				return err
			}
			continue
		}
		name := tok.String()
		key := prefix + name
		child := n.children[name]
		switch {
		case child == nil:
			switch {
			case w.unknown != nil:
				w.unknown.add(key, false, w.unknownKey(pos, n, name, key))
			case w.s.unknownKeys() != IgnoreUnknownKeys:
				w.errs.add(w.unknownKey(pos, n, name, key))
			}
			err = w.dec.SkipValue()
		case child.alias != "":
			err = w.oldKey(child, pos)
		case child.entry != nil:
			err = w.value(child.entry)
		default:
			err = w.inner(child, key)
		}
		if err != nil {
			return err
		}
	}
	_, err := w.dec.ReadToken() // }
	return err
}

// unknownKey returns the error of key, the unknown key name of the mapping
// of node n. A dotted name that is a key below n, written flat rather than
// nested, gets a hint.
func (w *walker) unknownKey(pos yamltext.Position, n *node, name, key string) *Error {
	err := fmt.Errorf("%w %s", ErrUnknownKey, quote(key))
	if strings.Contains(name, ".") && n.find(name) != nil {
		names := strings.Split(name, ".")
		hint := strings.Join(names, ": {") + ": ..." + strings.Repeat("}", len(names)-1)
		err = &messageError{fmt.Sprintf("%v (keys nest in files: %s)", err, hint), err}
	}
	return fileError(w.path, pos, truncate(key), err)
}

// unknownKeys collects the unknown keys of a file for a read that warns
// about them (see options.unknownRead and Status.UnknownKeys). If
// mode.track, seen collects the entry of each, its identity, past
// maxErrors too. If mode.refuse, an unknown key whose entry is not in
// mode.known is refused instead: its error goes to refused.
type unknownKeys struct {
	path    string
	mode    unknownRead
	cur     *base // the var whose value the walker is reading
	keys    []unknownKey
	found   int // the unknown keys, listed in keys up to maxErrors
	seen    []string
	refused errorList
}

// An unknownKey is an unknown key of a file, collected by unknownKeys.
type unknownKey struct {
	entry string // of Status.UnknownKeys: the path of the file and the key
	err   *Error // the error the key would have been
}

// field records, as a warning, the error of an unknown field in the
// struct value of the var being read, which package yaml reports to a
// read that warns about unknown keys (see yaml.ReportUnknownKeys). The key
// is that of the var followed by the path to the field. For a secret var,
// the error is redacted and the key is that of the var only.
func (u *unknownKeys) field(err error) {
	b := u.cur
	e, ok := yamlError(u.path, b, err).(*Error)
	if !ok || b == nil {
		return
	}
	if b.secret {
		u.add(b.key, true, e)
		return
	}
	_, _, ptr, _ := yaml.Position(err)
	u.add(strings.Join(slices.Collect(ptr.Tokens()), "."), false, e)
}

// add adds an unknown key with e, the error it would have been. If
// redacted, key is that of the secret var whose value holds the unknown
// key. It lists at most maxErrors keys and counts the others.
func (u *unknownKeys) add(key string, redacted bool, e *Error) {
	entry := u.path + ": " + quote(key)
	if redacted {
		entry += " (redacted)"
	}
	if u.mode.track {
		if _, found := slices.BinarySearch(u.mode.known, entry); !found && u.mode.refuse {
			u.refused.add(e)
			return
		}
		u.seen = append(u.seen, entry)
	}
	if u.found++; u.found > maxErrors {
		return
	}
	u.keys = append(u.keys, unknownKey{entry: entry, err: e})
}

// listUnknownKeys returns the entries of the unknown keys of files for
// Status.UnknownKeys, sorted, each once, and the records that Warn logs
// for them, in the same order, with an entry "path: and N more unknown
// keys" for a file with more than maxErrors.
func listUnknownKeys(files []*unknownKeys) ([]string, []*Error) {
	var keys []unknownKey
	for _, u := range files {
		keys = append(keys, u.keys...)
		if n := u.found - maxErrors; n > 0 {
			err := fmt.Errorf("%d more unknown keys, not listed", n)
			keys = append(keys, unknownKey{entry: fmt.Sprintf("%s: and %d more unknown keys", u.path, n),
				err: newError("", SourceFile, u.path, err)})
		}
	}
	slices.SortStableFunc(keys, func(a, b unknownKey) int { return strings.Compare(a.entry, b.entry) })
	keys = slices.CompactFunc(keys, func(a, b unknownKey) bool { return a.entry == b.entry })
	entries, errs := make([]string, len(keys)), make([]*Error, len(keys))
	for i, k := range keys {
		entries[i], errs[i] = k.entry, k.err
	}
	return entries, errs
}

// value reads the value of a var at its key.
func (w *walker) value(e entry) error {
	st, err := w.read(e, e.common().key)
	if err != nil || !st.ok {
		return err
	}
	w.use(e, st)
	return nil
}

// use makes st, a value of e read from the file, the value of the files
// for e, unless it fails a check of e.
func (w *walker) use(e entry, st staged) {
	b := e.common()
	if !b.merge { // the value of a var that merges is checked once every file is read
		if err := e.validate(st.value); err != nil {
			w.errs.add(newError(b.key, SourceFile, st.origin, err))
			return
		}
	}
	w.vals[b.index] = st
	if w.given != nil {
		w.given[b.index] = true
	}
}

// read reads the value of a var at path, its key or one of its old keys,
// onto the value of the files before. A null, explicit or an empty node,
// gives none (st.ok is false), so the files before or the default apply
// (see "Sources and precedence" in the package docs).
func (w *walker) read(e entry, path string) (staged, error) {
	b := e.common()
	if w.unknown != nil {
		w.unknown.cur = b // for unknownKeys.field
	}
	pos := w.dec.PeekPosition()
	tok, err := w.dec.PeekToken()
	if err == nil && tok.Kind() == yamltext.KindNull {
		_, err = w.dec.ReadToken() // provides no value
		return staged{}, err
	}
	v, err := e.decode(w.dec, w.vals[b.index])
	origin := positionOrigin(w.path, pos)
	if p, ok := err.(*PanicError); ok {
		return staged{}, newError(b.key, SourceFile, origin, p) // stops the walk, as dec is left anywhere
	}
	if err != nil {
		return staged{}, yamlErrorAt(w.path, b, path, err)
	}
	return staged{ok: true, value: v, origin: origin}, nil
}

// oldKey reads the value of the var of n, an old key (see Alias) at the
// position pos, and records the use of the old key. The value applies
// once the file is read, if the file does not give the key of the var (see
// useOldKeys). It is read either way, so that a YAML error in it is an
// error even when the file gives the key of the var.
func (w *walker) oldKey(n *node, pos yamltext.Position) error {
	b := n.entry.common()
	w.uses = append(w.uses, fileAliasUse(w.path, pos, n.alias, b.key))
	st, err := w.read(n.entry, n.alias)
	if err != nil || !st.ok {
		return err
	}
	w.old = append(w.old, oldValue{n.entry, st})
	return nil
}

// useOldKeys makes the values read at old keys the values of the files
// for their vars whose key the file does not give: for each var, the
// last one read.
func (w *walker) useOldKeys() {
	for i := len(w.old) - 1; i >= 0; i-- {
		if o := w.old[i]; !w.given[o.e.common().index] {
			w.use(o.e, o.st)
			w.given[o.e.common().index] = true // the earlier ones are not used
		}
	}
}

// inner reads the value of an inner node of the tree of keys.
func (w *walker) inner(n *node, key string) error {
	switch w.dec.PeekKind() {
	case yamltext.KindBeginMapping:
		return w.mapping(n, key+".")
	case yamltext.KindNull: // provides no values
		_, err := w.dec.ReadToken()
		return err
	}
	w.errs.add(w.errorf(w.dec.PeekPosition(), key, "%s must be a mapping", key))
	return w.dec.SkipValue()
}

// errorf returns the error, at the given position of the file, of a
// problem with key (or none if key is empty), whose message names the key
// if needed.
func (w *walker) errorf(pos yamltext.Position, key, format string, args ...any) error {
	return fileError(w.path, pos, key, fmt.Errorf(format, args...))
}

// positionOrigin returns the origin of the position pos of the file at
// path: path:line:column.
func positionOrigin(path string, pos yamltext.Position) string {
	return fmt.Sprintf("%s:%d:%d", path, pos.Line, pos.Column)
}

// fileError returns the *Error of err at the given position of the file
// at path, about key (or none if key is empty), laid out as "midflight:
// path:line:column: message".
func fileError(path string, pos yamltext.Position, key string, err error) *Error {
	origin := positionOrigin(path, pos)
	return newErrorMsg(key, SourceFile, origin, err, "midflight: "+origin+": "+err.Error())
}

// pathError returns the *Error of err, an error of the operating system
// about the file at path, which names the path.
func pathError(path string, err error) *Error {
	return newErrorMsg("", SourceFile, path, err, "midflight: "+err.Error())
}

// yamlError returns err, a YAML error found in the file at path, as
// "midflight: path:line:column: key: message", where key is that of b, the
// var whose value was being read, if any. The YAML pointer of the message
// is relative to the value of b. For a secret var the message is redacted,
// as it may quote the value; otherwise the *Error wraps err.
func yamlError(path string, b *base, err error) error {
	key := ""
	if b != nil {
		key = b.key
	}
	return yamlErrorAt(path, b, key, err)
}

// yamlErrorAt is yamlError for the value of b at keyPath in the file: its
// key, or one of its old keys (see Alias).
func yamlErrorAt(path string, b *base, keyPath string, err error) error {
	if _, ok := err.(*Error); ok {
		return err
	}
	line, column, ptr, ok := yaml.Position(err)
	where := path
	if ok && line > 0 {
		where = fmt.Sprintf("%s:%d:%d", path, line, column)
	}
	switch {
	case b == nil:
		msg := plainMessage(err, ptr)
		return newErrorMsg("", SourceFile, where, &messageError{msg, err}, "midflight: "+where+": "+msg)
	case b.secret:
		return newError(b.key, SourceFile, where, fmt.Errorf("invalid value for %s (redacted)", b.key))
	}
	prefix := "/" + strings.ReplaceAll(keyPath, ".", "/")
	if rest, found := strings.CutPrefix(string(ptr), prefix); found && (rest == "" || rest[0] == '/') {
		ptr = yamltext.Pointer(rest)
	}
	msg := plainMessage(err, ptr)
	if hint := yamlHint(err); hint != "" {
		msg += " (" + hint + ")"
	}
	return newError(b.key, SourceFile, where, &messageError{msg, err})
}

// plainMessage returns the message of err, a YAML error, without its
// position, and with ptr as its YAML pointer.
func plainMessage(err error, ptr yamltext.Pointer) string {
	if se, ok := errors.AsType[*yaml.SemanticError](err); ok {
		plain := *se
		plain.ByteOffset, plain.Line, plain.Column, plain.YAMLPointer = 0, 0, 0, ptr
		fixSemanticError(&plain)
		if sx, ok := plain.Err.(*yamltext.SyntacticError); ok {
			inner := *sx
			inner.ByteOffset, inner.Line, inner.Column, inner.YAMLPointer = 0, 0, 0, ""
			plain.Err = &inner
		}
		return plain.Error()
	}
	if sx, ok := errors.AsType[*yamltext.SyntacticError](err); ok {
		plain := *sx
		plain.ByteOffset, plain.Line, plain.Column, plain.YAMLPointer = 0, 0, 0, ptr
		return plain.Error()
	}
	return err.Error()
}

// checkMergeKeys returns the errors of the merge keys (see isMergeKey) of
// data, the YAML document read from path, one per key with its position.
func checkMergeKeys(path string, data []byte) error {
	var errs errorList
	for pos := range mergeKeys(bytes.NewReader(data)) {
		errs.add(fileError(path, pos, "", errMergeKey))
	}
	return errs.err()
}

// checkSecretAliases returns the errors of the aliases in data, the YAML
// document read from path, that refer to an anchor on, inside or around
// the value of a secret var. Such an alias would copy the secret into the
// values of other vars, and into errors and logs. Anchors themselves are
// allowed. The walker reports the other problems of the document.
func (s *Set) checkSecretAliases(path string, data []byte) error {
	c := aliasCheck{
		path:    path,
		dec:     yamltext.NewDecoder(bytes.NewBuffer(data), yamltext.ExpandAliases(false)),
		anchors: make(map[string]string),
	}
	if tok, err := c.dec.PeekToken(); err != nil || tok.Kind() != yamltext.KindBeginMapping {
		return nil
	}
	_ = c.node(&s.root, "") // the walker reports the errors of the document
	return c.errs.err()
}

// An aliasCheck finds the aliases of a YAML document that copy a secret,
// following the tree of keys as the walker does.
type aliasCheck struct {
	path    string
	dec     *yamltext.Decoder
	anchors map[string]string // the key of the secret that an anchor holds, or ""
	errs    errorList
}

// node reads a node at the node n of the tree of keys (nil outside the
// tree, or inside the value of a var), within the value of the secret var
// with the key secret, if not empty.
func (c *aliasCheck) node(n *node, secret string) error {
	tok, err := c.dec.ReadToken()
	if err != nil {
		return err
	}
	return c.collection(tok, n, secret)
}

// collection checks tok, the token just read, and reads the rest of the
// node if it starts a collection (see node).
func (c *aliasCheck) collection(tok yamltext.Token, n *node, secret string) error {
	if anchor := tok.Anchor(); anchor != "" {
		held := secret
		if held == "" && n != nil {
			held = n.secret()
		}
		c.anchors[strings.Clone(anchor)] = held
	}
	switch tok.Kind() {
	case yamltext.KindAlias:
		if name := tok.String(); c.anchors[name] != "" {
			c.errs.add(fileError(c.path, c.dec.TokenPosition(), "", fmt.Errorf(
				"the alias %s copies the secret %s; secrets must not be copied", quote("*"+name), c.anchors[name])))
		}
	case yamltext.KindBeginSequence:
		for c.dec.PeekKind() != yamltext.KindEndSequence {
			if err := c.node(nil, secret); err != nil {
				return err
			}
		}
		_, err := c.dec.ReadToken()
		return err
	case yamltext.KindBeginMapping:
		for c.dec.PeekKind() != yamltext.KindEndMapping {
			key, err := c.dec.ReadToken()
			if err != nil {
				return err
			}
			if err := c.collection(key, nil, secret); err != nil {
				return err
			}
			var child *node
			if k := key.Kind(); n != nil && n.entry == nil && k != yamltext.KindBeginMapping && k != yamltext.KindBeginSequence && k != yamltext.KindAlias {
				child = n.children[key.String()]
			}
			childSecret := secret
			if childSecret == "" && child != nil && child.entry != nil && child.entry.common().secret {
				childSecret = child.entry.common().key
			}
			if err := c.node(child, childSecret); err != nil {
				return err
			}
		}
		_, err := c.dec.ReadToken()
		return err
	}
	return nil
}
