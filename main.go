package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"hash/maphash"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"unicode/utf8"
)

const (
	readBufferSize  = 64 * 1024        // bufio.Reader size for stdin and the existing file
	maxLineSize     = 16 * 1024 * 1024 // longest accepted line
	writeBufferSize = 256 * 1024       // buffer for stdout and the output file
)

type options struct {
	quiet      bool
	dryRun     bool
	ignoreCase bool
	lock       bool
	file       string
}

func main() {
	var opts options
	flag.BoolVar(&opts.quiet, "q", false, "quiet mode (no output at all)")
	flag.BoolVar(&opts.dryRun, "d", false, "don't append anything to the file, just print the new lines to stdout")
	flag.BoolVar(&opts.ignoreCase, "i", false, "case-insensitive comparison (output keeps the original case)")
	flag.BoolVar(&opts.lock, "l", false, "lock the file while reading and appending, so parallel znew runs on it don't duplicate or interleave lines")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: znew [-q] [-d] [-i] [-l] [file]\n\n")
		fmt.Fprintf(os.Stderr, "Reads lines from stdin, prints the ones not already in <file>, and appends them to it.\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	// The flag package stops at the first non-flag argument, so in
	// `znew subs.txt -d` the -d would be silently ignored and the file
	// modified. Refuse anything after the file name instead.
	if flag.NArg() > 1 {
		fmt.Fprintf(os.Stderr, "znew: unexpected argument %q after the file name (flags must come before it)\n", flag.Arg(1))
		flag.Usage()
		os.Exit(2)
	}
	opts.file = flag.Arg(0)

	// A closed stdout (e.g. `| head`) must not kill us before the file is
	// written; with SIGPIPE ignored the write returns EPIPE and we handle it.
	signal.Ignore(syscall.SIGPIPE)

	if err := run(opts, os.Stdin, os.Stdout, true); err != nil {
		fmt.Fprintf(os.Stderr, "znew: %v\n", err)
		os.Exit(1)
	}
}

// state holds everything that must be flushed consistently, including from
// the signal handler.
type state struct {
	mu           sync.Mutex
	stdout       *bufio.Writer
	stdoutBroken bool
	file         *os.File
	fileW        *bufio.Writer
	needNewline  bool // existing file does not end with '\n'
}

func (s *state) flush() error {
	var firstErr error
	if s.stdout != nil && !s.stdoutBroken {
		if err := s.stdout.Flush(); err != nil {
			if !isBrokenPipe(err) {
				firstErr = fmt.Errorf("writing stdout: %w", err)
			}
			s.stdoutBroken = true
		}
	}
	if s.fileW != nil {
		if err := s.fileW.Flush(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("writing %s: %w", s.file.Name(), err)
		}
	}
	return firstErr
}

func (s *state) close() error {
	err := s.flush()
	if s.file != nil {
		if cerr := s.file.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing %s: %w", s.file.Name(), cerr)
		}
		s.file = nil
	}
	return err
}

func run(opts options, in io.Reader, out io.Writer, handleSignals bool) (err error) {
	seen := newSet(opts.ignoreCase)
	st := &state{}

	// Open (and with -l, lock) the output before reading it, so another
	// locked writer can't append between our read and our appends. The
	// existing lines are read through the same descriptor, so the file we
	// dedupe against is the one we lock and append to, even if the path is
	// replaced in between.
	if opts.file != "" && !opts.dryRun {
		f, err := os.OpenFile(opts.file, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o644)
		if err != nil {
			return fmt.Errorf("opening %s for writing: %w", opts.file, err)
		}
		if opts.lock {
			if err := lockFile(f); err != nil {
				f.Close()
				return fmt.Errorf("locking %s: %w", opts.file, err)
			}
		}
		if st.needNewline, err = loadExisting(f, seen); err != nil {
			f.Close()
			// Appending without a complete view of the file would write duplicates.
			return err
		}
		st.file = f
		st.fileW = bufio.NewWriterSize(f, writeBufferSize)
	} else if opts.file != "" {
		f, err := os.Open(opts.file)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// nothing to compare against
		case err != nil:
			return fmt.Errorf("reading %s: %w", opts.file, err)
		default:
			_, err = loadExisting(f, seen)
			f.Close()
			if err != nil {
				return err
			}
		}
	}

	if !opts.quiet {
		st.stdout = bufio.NewWriterSize(out, writeBufferSize)
	}
	// Signal handling is set up before the deferred close below, so it is
	// still active while that close flushes (defers run last-in, first-out).
	if handleSignals {
		sigs := make(chan os.Signal, 1)
		done := make(chan struct{})
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
		defer func() {
			signal.Stop(sigs)
			close(done) // let the handler goroutine exit on a normal return
		}()
		go func() {
			var sig os.Signal
			select {
			case sig = <-sigs:
			case <-done:
				return
			}
			st.mu.Lock()
			_ = st.close()
			code := 130
			if sig == syscall.SIGTERM {
				code = 143
			}
			os.Exit(code)
		}()
	}

	defer func() {
		st.mu.Lock()
		if cerr := st.close(); cerr != nil && err == nil {
			err = cerr
		}
		st.mu.Unlock()
	}()

	if st.stdout == nil && st.fileW == nil {
		// Nothing to produce (-q with no file, or -q -d). Still consume stdin
		// so the producer doesn't die on a broken pipe.
		_, err := io.Copy(io.Discard, in)
		return err
	}

	br := bufio.NewReaderSize(in, readBufferSize)
	lr := lineReader{r: br}
	for {
		line, rerr := lr.next()
		if len(line) > 0 {
			st.mu.Lock()
			werr := processLine(st, seen, line)
			// Flush only when the next read would hit the OS (and might block),
			// so output stays batched under load but is never held back while
			// the producer is idle (e.g. `tail -f | znew`).
			if werr == nil && br.Buffered() == 0 {
				werr = st.flush()
			}
			done := st.stdoutBroken && st.fileW == nil
			st.mu.Unlock()
			if werr != nil {
				return werr
			}
			if done {
				return nil // nobody is listening and there's no file to update
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return nil
			}
			return fmt.Errorf("reading stdin: %w", rerr)
		}
	}
}

func processLine(st *state, seen *set, line []byte) error {
	if !seen.add(line) {
		return nil
	}
	if st.stdout != nil && !st.stdoutBroken {
		if err := writeLine(st.stdout, line, false); err != nil {
			if !isBrokenPipe(err) {
				return fmt.Errorf("writing stdout: %w", err)
			}
			st.stdoutBroken = true
		}
	}
	if st.fileW != nil {
		if err := writeLine(st.fileW, line, st.needNewline); err != nil {
			return fmt.Errorf("writing %s: %w", st.file.Name(), err)
		}
		st.needNewline = false
	}
	return nil
}

// writeLine writes line and a newline to w, preceded by a newline when
// leadingNewline is set (the existing file didn't end with one).
func writeLine(w *bufio.Writer, line []byte, leadingNewline bool) error {
	if leadingNewline {
		if err := w.WriteByte('\n'); err != nil {
			return err
		}
	}
	if _, err := w.Write(line); err != nil {
		return err
	}
	return w.WriteByte('\n')
}

// loadExisting reads the lines of f, from its start, into seen. It reports
// whether the file is non-empty and lacks a trailing newline. f may be opened
// with O_APPEND: moving its offset for reading doesn't affect where appends go.
func loadExisting(f *os.File, seen *set) (bool, error) {
	fn := f.Name()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, fmt.Errorf("reading %s: %w", fn, err)
	}

	needNewline := false
	if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err == nil && last[0] != '\n' {
			needNewline = true
		}
	}

	lr := lineReader{r: bufio.NewReaderSize(f, readBufferSize)}
	for {
		line, err := lr.next()
		if len(line) > 0 {
			seen.add(line)
		}
		if err != nil {
			if err == io.EOF {
				return needNewline, nil
			}
			return false, fmt.Errorf("reading %s: %w", fn, err)
		}
	}
}

// lineReader yields whitespace-trimmed lines. The returned slice is only valid
// until the next call.
type lineReader struct {
	r       *bufio.Reader
	scratch []byte
}

var errLineTooLong = fmt.Errorf("line longer than %d bytes", maxLineSize)

func (l *lineReader) next() ([]byte, error) {
	frag, err := l.r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		l.scratch = append(l.scratch[:0], frag...)
		for err == bufio.ErrBufferFull {
			frag, err = l.r.ReadSlice('\n')
			if len(l.scratch)+len(frag) > maxLineSize {
				return nil, errLineTooLong
			}
			l.scratch = append(l.scratch, frag...)
		}
		frag = l.scratch
	}
	return bytes.TrimSpace(frag), err
}

// set remembers lines by a 128-bit hash (two independently seeded 64-bit
// maphash values) instead of their bytes. That keeps memory flat regardless
// of line length (about a third of storing the strings) while a collision
// stays out of reach: ~1e-20 even at a billion lines.
type set struct {
	m          map[[2]uint64]struct{}
	s1, s2     maphash.Seed
	ignoreCase bool
	lower      []byte
}

func newSet(ignoreCase bool) *set {
	return &set{
		m:          make(map[[2]uint64]struct{}),
		s1:         maphash.MakeSeed(),
		s2:         maphash.MakeSeed(),
		ignoreCase: ignoreCase,
	}
}

// add inserts line and reports whether it was new.
func (s *set) add(line []byte) bool {
	if s.ignoreCase {
		line = s.fold(line)
	}
	key := [2]uint64{maphash.Bytes(s.s1, line), maphash.Bytes(s.s2, line)}
	if _, ok := s.m[key]; ok {
		return false
	}
	s.m[key] = struct{}{}
	return true
}

func (s *set) fold(b []byte) []byte {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return bytes.ToLower(b)
		}
	}
	s.lower = s.lower[:0]
	for _, c := range b {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		s.lower = append(s.lower, c)
	}
	return s.lower
}

func isBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}
