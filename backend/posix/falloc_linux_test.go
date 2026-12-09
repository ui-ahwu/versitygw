// Copyright 2026 Versity Software
// This file is licensed under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

//go:build linux

package posix

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/versity/versitygw/auth"
)

// TestFallocCachesUnsupported checks that a fallocate rejection is stored for
// the bucket path and that the next upload on that path skips the syscall.
func TestFallocCachesUnsupported(t *testing.T) {
	bucket := filepath.Join(t.TempDir(), "bucket")
	p := &Posix{}

	var calls int
	real := fallocate
	defer func() { fallocate = real }()
	fallocate = func(fd int, mode uint32, off, length int64) error {
		calls++
		return syscall.EOPNOTSUPP
	}

	open := func() *tmpfile {
		f, err := os.CreateTemp(t.TempDir(), "falloc")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return &tmpfile{f: f, bucket: bucket, size: 1 << 20}
	}

	p.falloc(open())
	if calls != 1 {
		t.Fatalf("first upload: %d fallocate calls, want 1", calls)
	}
	if _, ok := p.fallocUnsupported.Load(bucket); !ok {
		t.Fatal("bucket path not cached after EOPNOTSUPP")
	}

	p.falloc(open())
	if calls != 1 {
		t.Fatalf("second upload: %d fallocate calls, want 1 (skipped)", calls)
	}
}

// TestFallocSkipsCachedBucket checks on a preallocating filesystem that a
// cached path skips the call (st_blocks stays 0) while a fresh one allocates.
func TestFallocSkipsCachedBucket(t *testing.T) {
	const size = 1 << 20
	dir := t.TempDir()
	p := &Posix{}

	blocks := func(cached bool) int64 {
		bucket := filepath.Join(dir, "bucket")
		if cached {
			bucket = filepath.Join(dir, "cached")
			p.fallocUnsupported.Store(bucket, struct{}{})
		}
		f, err := os.CreateTemp(dir, "falloc")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		p.falloc(&tmpfile{f: f, bucket: bucket, size: size})
		var st syscall.Stat_t
		if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
			t.Fatal(err)
		}
		return st.Blocks
	}

	if blocks(false) == 0 {
		t.Skip("filesystem does not preallocate")
	}
	if got := blocks(true); got != 0 {
		t.Fatalf("cached bucket: st_blocks = %d, want 0", got)
	}
}

// TestFallocReturnsNoSpace checks that EDQUOT and ENOSPC from fallocate reach
// the caller, so the upload is refused at once, and that any other error is
// still ignored.
func TestFallocReturnsNoSpace(t *testing.T) {
	real, realFree := fallocate, freeSpace
	defer func() { fallocate, freeSpace = real, realFree }()
	freeSpace = func(string) (uint64, error) { return 0, nil }

	for _, tc := range []struct {
		errno syscall.Errno
		want  error
	}{
		{syscall.EDQUOT, syscall.EDQUOT},
		{syscall.ENOSPC, syscall.ENOSPC},
		{syscall.EIO, nil},
	} {
		fallocate = func(fd int, mode uint32, off, length int64) error { return tc.errno }
		f, err := os.CreateTemp(t.TempDir(), "falloc")
		if err != nil {
			t.Fatal(err)
		}
		p := &Posix{}
		got := p.falloc(&tmpfile{f: f, bucket: "bucket", size: 1 << 20})
		f.Close()
		if got != tc.want {
			t.Errorf("fallocate %v: falloc returned %v, want %v", tc.errno, got, tc.want)
		}
	}
}

// TestOpenTmpFileRefusesNoSpace checks that openTmpFile returns the fallocate
// ENOSPC before any data is written and leaves no temp file behind.
func TestOpenTmpFileRefusesNoSpace(t *testing.T) {
	real, realFree := fallocate, freeSpace
	defer func() { fallocate, freeSpace = real, realFree }()
	fallocate = func(fd int, mode uint32, off, length int64) error { return syscall.ENOSPC }
	freeSpace = func(string) (uint64, error) { return 0, nil }

	dir := t.TempDir()
	for _, forceNoTmpFile := range []bool{false, true} {
		p := &Posix{newDirPerm: 0o755, newFilePerm: 0o644, forceNoTmpFile: forceNoTmpFile}
		f, err := p.openTmpFile(dir, "bucket", "obj", 1<<20, auth.Account{}, true, odirectNotAllowed)
		if f != nil {
			f.cleanup()
		}
		if !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("forceNoTmpFile=%v: err %v, want ENOSPC", forceNoTmpFile, err)
		}
		left, _ := os.ReadDir(dir)
		if len(left) != 0 {
			t.Fatalf("forceNoTmpFile=%v: %d files left in the temp dir", forceNoTmpFile, len(left))
		}
	}
}

// TestNoSpaceErrSortsENOSPC checks how a fallocate ENOSPC is sorted: an object
// that fits in the bucket's free space goes on (ZFS refuses early), one that
// fits only in the directory holding the bucket hit the bucket's quota
// (EDQUOT), and one that fits in neither found the filesystem full (ENOSPC).
func TestNoSpaceErrSortsENOSPC(t *testing.T) {
	realFree := freeSpace
	defer func() { freeSpace = realFree }()

	root := t.TempDir()
	pool := filepath.Join(t.TempDir(), "pool")
	for _, d := range []string{filepath.Join(root, "bkt"), filepath.Join(pool, "linked")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(pool, "linked"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name                string
		bucket              string
		bucketFree, dirFree uint64
		want                error
	}{
		{"fits in the bucket", "bkt", 120, 0, nil},
		{"bucket quota", "bkt", 100, 1000, syscall.EDQUOT},
		{"filesystem full", "bkt", 100, 100, syscall.ENOSPC},
		{"bucket link, quota", "link", 100, 1000, syscall.EDQUOT},
		{"statfs fails", "bkt", 0, 0, syscall.ENOSPC},
	} {
		bucket := filepath.Join(root, tc.bucket)
		// the directory holding the bucket, after following a bucket link
		dir := root
		if tc.bucket == "link" {
			dir = pool
		}
		freeSpace = func(path string) (uint64, error) {
			switch path {
			case bucket:
				if tc.name == "statfs fails" {
					return 0, syscall.EIO
				}
				return tc.bucketFree, nil
			case dir:
				if tc.name == "statfs fails" {
					return 0, syscall.EIO
				}
				return tc.dirFree, nil
			}
			t.Errorf("%s: statfs of unexpected path %s", tc.name, path)
			return 0, syscall.ENOENT
		}
		if got := noSpaceErr(&tmpfile{bucket: bucket, size: 120}); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
