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
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/backend/meta"
	"github.com/versity/versitygw/s3response"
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
	noWait(t)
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
	noWait(t)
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
	noWait(t)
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

// TestFallocFreesPartialAllocation checks that a fallocate that fails with
// ENOSPC after taking part of the length (as ext4 does) leaves nothing
// allocated while the upload waits for room or is refused.
func TestFallocFreesPartialAllocation(t *testing.T) {
	noWait(t)
	real, realFree := fallocate, freeSpace
	defer func() { fallocate, freeSpace = real, realFree }()
	freeSpace = func(string) (uint64, error) { return 0, nil }
	fallocate = func(fd int, mode uint32, off, length int64) error {
		// take half of the length, then run out of space
		if err := syscall.Ftruncate(fd, length/2); err != nil {
			return err
		}
		return syscall.ENOSPC
	}

	f, err := os.CreateTemp(t.TempDir(), "falloc")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p := &Posix{}
	if err := p.falloc(&tmpfile{f: f, bucket: t.TempDir(), size: 1 << 20}); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("falloc: got %v, want ENOSPC", err)
	}
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Fatalf("temp file keeps %d bytes after a failed fallocate, want 0", fi.Size())
	}
}

// noWait makes an upload that does not fit be refused without waiting.
func noWait(t *testing.T) {
	real := noSpaceWait
	noSpaceWait = 0
	t.Cleanup(func() { noSpaceWait = real })
}

// TestNoSpaceErrWaitsForRoom checks that an upload that does not fit waits,
// for a bounded time, for the space a delete frees: it goes on as soon as the
// object fits, and is refused once noSpaceWait has passed.
func TestNoSpaceErrWaitsForRoom(t *testing.T) {
	realFree, realWait, realPoll := freeSpace, noSpaceWait, noSpacePoll
	defer func() { freeSpace, noSpaceWait, noSpacePoll = realFree, realWait, realPoll }()
	noSpaceWait, noSpacePoll = 200*time.Millisecond, 10*time.Millisecond

	root := t.TempDir()
	bucket := filepath.Join(root, "bkt")
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		fitsAfter int // reads of the bucket's free space before it fits, 0: never
		want      error
		minTime   time.Duration
		maxTime   time.Duration
	}{
		{"fits on the third read", 3, nil, 20 * time.Millisecond, 150 * time.Millisecond},
		{"never fits", 0, syscall.EDQUOT, 180 * time.Millisecond, 400 * time.Millisecond},
	} {
		reads := 0
		freeSpace = func(path string) (uint64, error) {
			if path != bucket {
				return 1000, nil // the directory holding the bucket has room
			}
			reads++
			if tc.fitsAfter > 0 && reads >= tc.fitsAfter {
				return 120, nil
			}
			return 100, nil
		}
		start := time.Now()
		got := noSpaceErr(&tmpfile{bucket: bucket, size: 120})
		took := time.Since(start)
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
		if took < tc.minTime || took > tc.maxTime {
			t.Errorf("%s: took %v, want %v to %v", tc.name, took, tc.minTime, tc.maxTime)
		}
		if tc.fitsAfter > 0 && reads != tc.fitsAfter {
			t.Errorf("%s: %d reads, want %d", tc.name, reads, tc.fitsAfter)
		}
		if tc.fitsAfter == 0 && reads > 21 {
			t.Errorf("%s: %d reads in a 200ms wait polled every 10ms", tc.name, reads)
		}
	}
}

// TestVersionCopiesIgnoreNoSpace checks that copying a version into or out of
// the versioning directory is never refused by a fallocate that cannot fit:
// the copy may clone the blocks and need no new space. A failed restore
// would leave the object removed and its previous version unreachable.
func TestVersionCopiesIgnoreNoSpace(t *testing.T) {
	// New() chdirs into the gateway root; restore the original working
	// directory when the test completes.
	t.Chdir(t.TempDir())

	for name, mkMeta := range metaModes(t) {
		t.Run(name, func(t *testing.T) {
			p := newTestPosix(t, func(t *testing.T) (meta.MetadataStorer, PosixOpts) {
				storer, opts := mkMeta(t)
				opts.VersioningDir = t.TempDir()
				return storer, opts
			})
			ctx := context.Background()
			bucket, key := "bucket", "obj"
			createTestBucket(t, p, bucket)
			if err := p.PutBucketVersioning(ctx, bucket, types.BucketVersioningStatusEnabled); err != nil {
				t.Fatal(err)
			}
			put := func(body []byte) string {
				t.Helper()
				out, err := p.PutObject(ctx, s3response.PutObjectInput{
					Bucket:        &bucket,
					Key:           &key,
					Body:          bytes.NewReader(body),
					ContentLength: aws.Int64(int64(len(body))),
				})
				if err != nil {
					t.Fatalf("put: %v", err)
				}
				return out.VersionID
			}
			v1 := put([]byte("version one"))
			v2 := put([]byte("two"))

			// from here every fallocate answers ENOSPC with no free space
			realFalloc, realFree := fallocate, freeSpace
			t.Cleanup(func() { fallocate, freeSpace = realFalloc, realFree })
			fallocate = func(int, uint32, int64, int64) error { return syscall.ENOSPC }
			freeSpace = func(string) (uint64, error) { return 0, nil }

			// deleting the current version restores v1 from the versioning
			// directory
			if _, err := p.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key, VersionId: &v2}); err != nil {
				t.Fatalf("delete version %v: %v", v2, err)
			}
			got, err := os.ReadFile(p.ObjectPath(bucket, key))
			if err != nil || string(got) != "version one" {
				t.Fatalf("after deleting %v: object %q, %v; want version %v", v2, got, err, v1)
			}

			// a delete marker archives v1 into the versioning directory
			if _, err := p.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key}); err != nil {
				t.Fatalf("delete: %v", err)
			}
			got, err = os.ReadFile(filepath.Join(p.versioningDir, bucket, genObjVersionKey(key), v1))
			if err != nil || string(got) != "version one" {
				t.Fatalf("archived %v: %q, %v", v1, got, err)
			}
		})
	}
}
