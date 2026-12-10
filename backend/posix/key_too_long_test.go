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

package posix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend/meta"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"
)

// A key whose last component is longer than the filesystem allows must fail
// with KeyTooLongError wherever it lands: at the bucket root, under an
// existing directory, and under a directory that does not exist yet. A put
// under a new directory and every multipart upload first check the name when
// the object is published.
func TestPublishKeyTooLong(t *testing.T) {
	long := strings.Repeat("a", 256)
	keys := map[string]string{
		"root":         long,
		"existing dir": "exist/" + long,
		"new dir":      "newdir/" + long,
	}
	ops := map[string]func(p *Posix, bucket, key string) error{
		"put": func(p *Posix, bucket, key string) error {
			_, err := testPut(p, bucket, key, []byte("x"), nil, nil)
			return err
		},
		"copy": func(p *Posix, bucket, key string) error {
			_, err := p.CopyObject(context.Background(), s3response.CopyObjectInput{
				Bucket:              &bucket,
				Key:                 &key,
				CopySource:          aws.String(bucket + "/exist/src"),
				ExpectedBucketOwner: aws.String(""),
			})
			return err
		},
		"multipart": completeOnePart,
	}

	for _, noTmp := range []bool{false, true} {
		p, err := New(t.TempDir(), meta.XattrMeta{}, PosixOpts{NewDirPerm: 0755, ForceNoTmpFile: noTmp, CopyObjectThreshold: 1 << 20})
		if err != nil {
			t.Fatalf("new posix: %v", err)
		}
		createTestBucket(t, p, "bucket")
		if _, err := testPut(p, "bucket", "exist/src", []byte("x"), nil, nil); err != nil {
			t.Fatalf("put source: %v", err)
		}
		for opName, op := range ops {
			for where, key := range keys {
				t.Run(fmt.Sprintf("notmp=%v/%s/%s", noTmp, opName, where), func(t *testing.T) {
					err := op(p, "bucket", key)
					var ktl s3err.KeyTooLongError
					if !errors.As(err, &ktl) {
						t.Fatalf("got %v, want KeyTooLongError", err)
					}
				})
			}
		}
	}
}

// completeOnePart uploads key as a one part multipart upload. Any error
// before the upload is completed is returned as is, so a key that is
// rejected early is reported the same way as one rejected on completion.
func completeOnePart(p *Posix, bucket, key string) error {
	ctx := context.Background()
	mp, err := p.CreateMultipartUpload(ctx, s3response.CreateMultipartUploadInput{
		Bucket: &bucket,
		Key:    &key,
	})
	if err != nil {
		return err
	}
	body := []byte("x")
	part, err := p.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        &bucket,
		Key:           &key,
		UploadId:      &mp.UploadId,
		PartNumber:    aws.Int32(1),
		ContentLength: aws.Int64(int64(len(body))),
		Body:          bytes.NewReader(body),
	})
	if err != nil {
		return err
	}
	_, _, err = p.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   &bucket,
		Key:      &key,
		UploadId: &mp.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: []types.CompletedPart{{ETag: part.ETag, PartNumber: aws.Int32(1)}},
		},
	})
	return err
}

// An upload refused when the object is published must not leave behind the
// parent directories that publishing made: they hold no object, so a listing
// shows nothing, but they keep the bucket from being deleted. Directories
// that hold other objects, or that were uploaded as objects, stay.
func TestPublishFailureRemovesNewParents(t *testing.T) {
	long := strings.Repeat("a", 256)
	ops := map[string]func(p *Posix, bucket, key string) error{
		"put": func(p *Posix, bucket, key string) error {
			_, err := testPut(p, bucket, key, []byte("x"), nil, nil)
			return err
		},
		"multipart": completeOnePart,
	}

	for _, noTmp := range []bool{false, true} {
		for opName, op := range ops {
			t.Run(fmt.Sprintf("notmp=%v/%s", noTmp, opName), func(t *testing.T) {
				root := t.TempDir()
				p, err := New(root, meta.XattrMeta{}, PosixOpts{NewDirPerm: 0755, ForceNoTmpFile: noTmp})
				if err != nil {
					t.Fatalf("new posix: %v", err)
				}
				createTestBucket(t, p, "bucket")
				if _, err := testPut(p, "bucket", "exist/obj", []byte("x"), nil, nil); err != nil {
					t.Fatalf("put exist/obj: %v", err)
				}
				if _, err := testPut(p, "bucket", "dirobj/", nil, nil, nil); err != nil {
					t.Fatalf("put dirobj/: %v", err)
				}

				for _, key := range []string{"newdir/sub/" + long, "exist/new/" + long, "dirobj/new/" + long} {
					var ktl s3err.KeyTooLongError
					if err := op(p, "bucket", key); !errors.As(err, &ktl) {
						t.Fatalf("%s: got %v, want KeyTooLongError", key, err)
					}
				}

				bucketPath := filepath.Join(root, "bucket")
				for _, gone := range []string{"newdir", "exist/new", "dirobj/new"} {
					if _, err := os.Stat(filepath.Join(bucketPath, gone)); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("%s: stat err %v, want not exist", gone, err)
					}
				}
				for _, kept := range []string{"exist/obj", "dirobj"} {
					if _, err := os.Stat(filepath.Join(bucketPath, kept)); err != nil {
						t.Errorf("%s: %v, want kept", kept, err)
					}
				}

				for _, key := range []string{"exist/obj", "dirobj/"} {
					if _, err := p.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String("bucket"), Key: aws.String(key)}); err != nil {
						t.Fatalf("delete %s: %v", key, err)
					}
				}
				if err := p.DeleteBucket(context.Background(), "bucket"); err != nil {
					t.Fatalf("delete bucket: %v", err)
				}
			})
		}
	}
}
