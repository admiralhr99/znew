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
	flag.Bool("t", true, "trim leading and trailing whitespace (always on; accepted for anew compatibility)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: znew [-q] [-d] [-i] [-l] [file]\n\n")
		fmt.Fprintf(os.Stderr, "Reads lines from stdin, prints the ones not already in <file>, and appends them to it.\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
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
	// locked writer can't append between our read and our appends.
	if opts.file != "" && !opts.dryRun {
		f, err := os.OpenFile(opts.file, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			return fmt.Errorf("opening %s for writing: %w", opts.file, err)
		}
		if opts.lock {
			if err := lockFile(f); err != nil {
				f.Close()
				return fmt.Errorf("locking %s: %w", opts.file, err)
			}
		}
		st.file = f
		st.fileW = bufio.NewWriterSize(f, writeBufferSize)
	}
	if opts.file != "" {
		st.needNewline, err = loadExisting(opts.file, seen)
		if err != nil {
			if st.file != nil {
				st.file.Close()
			}
			// Appending without a complete view of the file would write duplicates.
			return err
		}
	}

	if !opts.quiet {
		st.stdout = bufio.NewWriterSize(out, writeBufferSize)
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

	if handleSignals {
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sigs)
		go func() {
			sig, ok := <-sigs
			if !ok {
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
		st.stdout.Write(line)
		if err := st.stdout.WriteByte('\n'); err != nil {
			if !isBrokenPipe(err) {
				return fmt.Errorf("writing stdout: %w", err)
			}
			st.stdoutBroken = true
		}
	}
	if st.fileW != nil {
		if st.needNewline {
			st.fileW.WriteByte('\n')
			st.needNewline = false
		}
		st.fileW.Write(line)
		if err := st.fileW.WriteByte('\n'); err != nil {
			return fmt.Errorf("writing %s: %w", st.file.Name(), err)
		}
	}
	return nil
}

// loadExisting reads fn into seen. It reports whether the file is non-empty
// and lacks a trailing newline. A missing file is not an error.
func loadExisting(fn string, seen *set) (bool, error) {
	f, err := os.Open(fn)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("reading %s: %w", fn, err)
	}
	defer f.Close()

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
