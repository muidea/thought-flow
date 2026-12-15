package objectlocation

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestPublishFileExclusivePrimaryPath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "report.json")
	want := []byte("{\"status\":\"ok\"}\n")

	if err := PublishFileExclusive(target, want, 0o600, ".record-*"); err != nil {
		t.Fatalf("PublishFileExclusive() error = %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("content mismatch: got %q want %q", got, want)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "report.json" {
		t.Fatalf("unexpected directory entries: %v", entries)
	}

	if err := PublishFileExclusive(target, []byte("overwrite\n"), 0o600, ".record-*"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate publish error = %v, want os.ErrExist", err)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile() after duplicate error = %v", err)
	}
	if !bytes.Equal(after, want) {
		t.Fatalf("duplicate publish altered target bytes: got %q want %q", after, want)
	}
}

func TestPublishFileExclusiveFallsBackWhenLinkUnsupported(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "EOPNOTSUPP", err: syscall.EOPNOTSUPP},
		{name: "ENOTSUP", err: syscall.ENOTSUP},
		{name: "ENOSYS", err: syscall.ENOSYS},
		{name: "ErrUnsupported", err: errors.ErrUnsupported},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevLink := linkFile
			linkFile = func(oldname, newname string) error {
				return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: tc.err}
			}
			t.Cleanup(func() { linkFile = prevLink })

			dir := t.TempDir()
			target := filepath.Join(dir, "published.md")
			want := []byte("# Exclusive fallback content\n")

			if err := PublishFileExclusive(target, want, 0o644, ".publish-*.tmp"); err != nil {
				t.Fatalf("PublishFileExclusive() error = %v", err)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("ReadFile() error = %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("content mismatch: got %q want %q", got, want)
			}
			info, err := os.Stat(target)
			if err != nil {
				t.Fatalf("Stat() error = %v", err)
			}
			if info.Mode().Perm() != 0o644 {
				t.Fatalf("mode = %o, want 0644", info.Mode().Perm())
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("ReadDir() error = %v", err)
			}
			if len(entries) != 1 || entries[0].Name() != "published.md" {
				t.Fatalf("unexpected directory entries: %v", entries)
			}

			if err := PublishFileExclusive(target, []byte("overwrite\n"), 0o644, ".publish-*.tmp"); !errors.Is(err, os.ErrExist) {
				t.Fatalf("duplicate publish error = %v, want os.ErrExist", err)
			}
			after, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("ReadFile() after duplicate error = %v", err)
			}
			if !bytes.Equal(after, want) {
				t.Fatalf("duplicate publish altered target bytes: got %q want %q", after, want)
			}

			outsideTarget := filepath.Join(t.TempDir(), "escape.md")
			symlinkPath := filepath.Join(dir, "dangling.md")
			if err := os.Symlink(outsideTarget, symlinkPath); err != nil {
				t.Fatalf("Symlink() error = %v", err)
			}
			if err := PublishFileExclusive(symlinkPath, []byte("escape\n"), 0o600, ".publish-*.tmp"); !errors.Is(err, os.ErrExist) {
				t.Fatalf("dangling symlink publish error = %v, want os.ErrExist", err)
			}
			if _, err := os.Stat(outsideTarget); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dangling symlink target was created or accessible: %v", err)
			}
		})
	}
}

func TestPublishFileExclusiveDoesNotFallbackOnOtherLinkErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "EACCES", err: syscall.EACCES},
		{name: "EPERM", err: syscall.EPERM},
		{name: "EEXIST", err: syscall.EEXIST},
		{name: "ENOSPC", err: syscall.ENOSPC},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevLink := linkFile
			linkFile = func(oldname, newname string) error {
				return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: tc.err}
			}
			t.Cleanup(func() { linkFile = prevLink })

			dir := t.TempDir()
			target := filepath.Join(dir, "blocked.json")

			err := PublishFileExclusive(target, []byte("blocked\n"), 0o600, ".record-*")
			if !errors.Is(err, tc.err) {
				t.Fatalf("PublishFileExclusive() error = %v, want %v", err, tc.err)
			}
			if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("target should not exist on non-unsupported link error: %v", statErr)
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatalf("ReadDir() error = %v", readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("expected clean directory after link failure, got %v", entries)
			}
		})
	}
}

func TestPublishFileExclusiveFallbackConcurrentExclusivity(t *testing.T) {
	prevLink := linkFile
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EOPNOTSUPP}
	}
	t.Cleanup(func() { linkFile = prevLink })

	dir := t.TempDir()
	target := filepath.Join(dir, "concurrent.dat")

	const workers = 8
	payloads := make([][]byte, workers)
	for i := range workers {
		payloads[i] = []byte(fmt.Sprintf("worker-%02d:%s\n", i, strings.Repeat("x", 4096)))
	}

	type outcome struct {
		idx      int
		err      error
		observed []byte
		readErr  error
	}
	results := make(chan outcome, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			err := PublishFileExclusive(target, payloads[idx], 0o600, ".record-*")
			var observed []byte
			var readErr error
			if errors.Is(err, os.ErrExist) {
				observed, readErr = os.ReadFile(target)
			}
			results <- outcome{idx: idx, err: err, observed: observed, readErr: readErr}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var winnerIdx = -1
	var winnerObserved [][]byte
	created, exists := 0, 0
	for res := range results {
		if res.err == nil {
			created++
			winnerIdx = res.idx
		} else if errors.Is(res.err, os.ErrExist) {
			exists++
			if res.readErr != nil {
				t.Fatalf("loser ReadFile() error = %v", res.readErr)
			}
			winnerObserved = append(winnerObserved, res.observed)
		} else {
			t.Fatalf("unexpected error: %v", res.err)
		}
	}
	if created != 1 || exists != workers-1 || winnerIdx < 0 {
		t.Fatalf("outcomes: created=%d exists=%d winnerIdx=%d", created, exists, winnerIdx)
	}
	want := payloads[winnerIdx]
	for i, got := range winnerObserved {
		if !bytes.Equal(got, want) {
			t.Fatalf("loser %d read partial or mismatched bytes (got len=%d want len=%d)", i, len(got), len(want))
		}
	}

	exclusivePathLocksMu.Lock()
	remainingLocks := len(exclusivePathLocks)
	exclusivePathLocksMu.Unlock()
	if remainingLocks != 0 {
		t.Fatalf("exclusivePathLocks leaked %d entries", remainingLocks)
	}
}

func TestPublishFileExclusiveFallbackCleansUpOnRenameError(t *testing.T) {
	prevLink := linkFile
	prevRename := renameFile
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EOPNOTSUPP}
	}
	injectedErr := errors.New("injected fallback rename failure")
	failRename := true
	renameFile = func(oldpath, newpath string) error {
		if failRename {
			return injectedErr
		}
		return os.Rename(oldpath, newpath)
	}
	t.Cleanup(func() {
		linkFile = prevLink
		renameFile = prevRename
	})

	dir := t.TempDir()
	target := filepath.Join(dir, "cleanup.json")

	if err := PublishFileExclusive(target, []byte("incomplete\n"), 0o600, ".record-*"); !errors.Is(err, injectedErr) {
		t.Fatalf("PublishFileExclusive() error = %v, want %v", err, injectedErr)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target should not exist after fallback rename error: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected staged temp file cleanup after rename failure, got %v", entries)
	}

	failRename = false
	want := []byte("complete\n")
	if err := PublishFileExclusive(target, want, 0o600, ".record-*"); err != nil {
		t.Fatalf("retry PublishFileExclusive() error = %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("retry content mismatch: got %q want %q", got, want)
	}
}

func TestPublishFileExclusiveFallbackNeverExposesPartialBytes(t *testing.T) {
	prevLink := linkFile
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EOPNOTSUPP}
	}
	t.Cleanup(func() { linkFile = prevLink })

	dir := t.TempDir()
	want := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	for i := range 50 {
		target := filepath.Join(dir, fmt.Sprintf("atomic-%02d.dat", i))
		ready := make(chan struct{})
		stop := make(chan struct{})
		readErrCh := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var once sync.Once
			for {
				got, err := os.ReadFile(target)
				once.Do(func() { close(ready) })
				if err == nil {
					if !bytes.Equal(got, want) {
						readErrCh <- fmt.Errorf("iteration %d: observed partial bytes len=%d want=%d", idx, len(got), len(want))
						return
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					readErrCh <- fmt.Errorf("iteration %d: unexpected read error: %w", idx, err)
					return
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}(i)

		<-ready
		err := PublishFileExclusive(target, want, 0o600, ".record-*")
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatalf("iteration %d: PublishFileExclusive() error = %v", i, err)
		}
		select {
		case rerr := <-readErrCh:
			t.Fatal(rerr)
		default:
		}
	}
}
