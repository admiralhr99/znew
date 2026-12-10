package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func runZnew(t *testing.T, opts options, input string) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(opts, strings.NewReader(input), &out, false); err != nil {
		t.Fatalf("run: %v", err)
	}
	return out.String()
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	fn := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(fn, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return fn
}

func readFile(t *testing.T, fn string) string {
	t.Helper()
	b, err := os.ReadFile(fn)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestNewLinesOnly(t *testing.T) {
	fn := writeFile(t, "a.example.com\nb.example.com\n")
	got := runZnew(t, options{file: fn}, "b.example.com\nc.example.com\nc.example.com\n\n  d.example.com  \r\n")
	if want := "c.example.com\nd.example.com\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got, want := readFile(t, fn), "a.example.com\nb.example.com\nc.example.com\nd.example.com\n"; got != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
}

func TestMissingTrailingNewline(t *testing.T) {
	fn := writeFile(t, "a\nb")
	runZnew(t, options{file: fn}, "b\nc\n")
	if got, want := readFile(t, fn), "a\nb\nc\n"; got != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
}

func TestNoNewlineAddedWhenNothingNew(t *testing.T) {
	fn := writeFile(t, "a\nb")
	runZnew(t, options{file: fn}, "a\nb\n")
	if got, want := readFile(t, fn), "a\nb"; got != want {
		t.Fatalf("file modified: %q, want %q", got, want)
	}
}

func TestFileCreated(t *testing.T) {
	fn := filepath.Join(t.TempDir(), "new.txt")
	got := runZnew(t, options{file: fn}, "x\ny\nx")
	if got != "x\ny\n" || readFile(t, fn) != "x\ny\n" {
		t.Fatalf("stdout=%q file=%q", got, readFile(t, fn))
	}
}

func TestDryRunAndQuiet(t *testing.T) {
	fn := writeFile(t, "a\n")
	if got := runZnew(t, options{file: fn, dryRun: true}, "a\nb\n"); got != "b\n" {
		t.Fatalf("dry-run stdout = %q", got)
	}
	if readFile(t, fn) != "a\n" {
		t.Fatal("dry-run modified the file")
	}
	if got := runZnew(t, options{file: fn, quiet: true}, "a\nb\n"); got != "" {
		t.Fatalf("quiet stdout = %q", got)
	}
	if readFile(t, fn) != "a\nb\n" {
		t.Fatal("quiet mode did not append")
	}
}

func TestIgnoreCase(t *testing.T) {
	fn := writeFile(t, "Admin.Example.com\n")
	got := runZnew(t, options{file: fn, ignoreCase: true}, "admin.example.COM\nAPI.example.com\napi.example.com\nÉté\nété\n")
	if want := "API.example.com\nÉté\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestLongLine(t *testing.T) {
	long := strings.Repeat("x", readBufferSize*3+17)
	got := runZnew(t, options{}, long+"\n"+long+"\nshort")
	if got != long+"\nshort\n" {
		t.Fatalf("long line mishandled (len %d)", len(got))
	}
}

func TestLineTooLong(t *testing.T) {
	err := run(options{}, strings.NewReader(strings.Repeat("x", maxLineSize+1)), &bytes.Buffer{}, false)
	if err == nil {
		t.Fatal("expected error for oversized line")
	}
}

func TestUnreadableExistingFileAborts(t *testing.T) {
	dir := t.TempDir() // a directory can be opened but not read as lines
	if err := run(options{file: dir}, strings.NewReader("a\n"), &bytes.Buffer{}, false); err == nil {
		t.Fatal("expected error when the existing file cannot be read")
	}
}

func TestParallelLockedWriters(t *testing.T) {
	fn := filepath.Join(t.TempDir(), "all.txt")
	// Each writer sees the same 2000 lines plus 500 of its own.
	inputs := make([]string, 6)
	for w := range inputs {
		var b strings.Builder
		for i := 0; i < 2000; i++ {
			fmt.Fprintf(&b, "shared-%d.example.com\n", i)
		}
		for i := 0; i < 500; i++ {
			fmt.Fprintf(&b, "w%d-%d.example.com\n", w, i)
		}
		inputs[w] = b.String()
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(inputs))
	for _, in := range inputs {
		wg.Add(1)
		go func(in string) {
			defer wg.Done()
			errs <- run(options{file: fn, quiet: true, lock: true}, strings.NewReader(in), io.Discard, false)
		}(in)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	lines := strings.Split(strings.TrimSuffix(readFile(t, fn), "\n"), "\n")
	seen := map[string]bool{}
	for _, l := range lines {
		if seen[l] {
			t.Fatalf("duplicate line %q", l)
		}
		if !strings.HasSuffix(l, ".example.com") {
			t.Fatalf("corrupted line %q", l)
		}
		seen[l] = true
	}
	if want := 2000 + 6*500; len(lines) != want {
		t.Fatalf("got %d lines, want %d", len(lines), want)
	}
}
