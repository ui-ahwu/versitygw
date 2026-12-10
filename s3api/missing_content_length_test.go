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

package s3api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/s3response"
)

// publicUploadBackend is an uploadBackend whose buckets let anyone put
// objects, and that copies objects without reading them.
type publicUploadBackend struct {
	uploadBackend
}

func (publicUploadBackend) GetBucketPolicy(context.Context, string) ([]byte, error) {
	return []byte(`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::bucketa/*"}]}`), nil
}

func (publicUploadBackend) CopyObject(context.Context, s3response.CopyObjectInput) (s3response.CopyObjectOutput, error) {
	return s3response.CopyObjectOutput{CopyObjectResult: &s3response.CopyObjectResult{}}, nil
}

// An upload sent with neither Content-Length nor Transfer-Encoding has no
// body, and is refused with MissingContentLength instead of storing an empty
// object, whether it is signed in its headers, presigned or anonymous. A
// chunked upload is refused on every path, as on the signed ones before. An
// upload with Content-Length: 0 still stores an empty object, and a request
// that sends no body, CopyObject, needs no length.
func TestUploadWithoutContentLength(t *testing.T) {
	const (
		host   = "s3.example.test"
		region = "us-east-1"
	)
	var received []byte
	root := testAdminRoot
	srv, err := New(publicUploadBackend{uploadBackend{received: &received}}, root, region,
		auth.NewIAMServiceSingle(auth.Account{Access: root.Access, Secret: root.Secret}),
		nil, nil, nil, nil,
		WithConcurrencyLimiter(10, 10),
		WithQuiet(),
	)
	if err != nil {
		t.Fatalf("new s3 server: %v", err)
	}
	creds := aws.Credentials{AccessKeyID: root.Access, SecretAccessKey: root.Secret}

	// the request line and headers of a header-signed PUT to target
	signed := func(target string, header map[string]string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, "http://"+host+target, nil)
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		for k, v := range header {
			req.Header.Set(k, v)
		}
		if err := v4.NewSigner().SignHTTP(context.Background(), creds, req, "UNSIGNED-PAYLOAD", "s3", region, time.Now()); err != nil {
			t.Fatalf("sign request: %v", err)
		}
		raw := "PUT " + target + " HTTP/1.1\r\nHost: " + host + "\r\n"
		for k := range req.Header {
			raw += k + ": " + req.Header.Get(k) + "\r\n"
		}
		return raw
	}

	// the request line and headers of a presigned PutObject
	client := s3.New(s3.Options{
		Region:       region,
		BaseEndpoint: aws.String("http://" + host),
		UsePathStyle: true,
		Credentials:  credentials.StaticCredentialsProvider{Value: creds},
	})
	presigned, err := s3.NewPresignClient(client).PresignPutObject(context.Background(),
		&s3.PutObjectInput{Bucket: aws.String("bucketa"), Key: aws.String("key")})
	if err != nil {
		t.Fatalf("presign: %v", err)
	}
	u, err := url.Parse(presigned.URL)
	if err != nil {
		t.Fatalf("parse presigned url: %v", err)
	}
	presign := "PUT " + u.RequestURI() + " HTTP/1.1\r\nHost: " + host + "\r\n"

	anonymous := "PUT /bucketa/key HTTP/1.1\r\nHost: " + host + "\r\nX-Amz-Content-Sha256: UNSIGNED-PAYLOAD\r\n"

	// an unsigned aws-chunked upload with a trailing checksum, as SDKs send
	awsChunkedBody := "5\r\nhello\r\n0\r\nx-amz-checksum-crc32:NhCmhg==\r\n\r\n"
	awsChunked := "PUT /bucketa/key HTTP/1.1\r\nHost: " + host + "\r\n" +
		"X-Amz-Content-Sha256: STREAMING-UNSIGNED-PAYLOAD-TRAILER\r\n" +
		"Content-Encoding: aws-chunked\r\nX-Amz-Decoded-Content-Length: 5\r\n" +
		"X-Amz-Trailer: x-amz-checksum-crc32\r\n" +
		"Content-Length: " + strconv.Itoa(len(awsChunkedBody)) + "\r\n\r\n" + awsChunkedBody

	const (
		noLength   = "\r\n"
		zeroLength = "Content-Length: 0\r\n\r\n"
		chunked    = "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n"
	)
	tests := []struct {
		name       string
		raw        string
		wantStatus int
		// the body stored, nil when nothing is
		wantStored []byte
	}{
		{"signed PutObject, no length", signed("/bucketa/key", nil) + noLength, http.StatusLengthRequired, nil},
		{"signed PutObject, Content-Length: 0", signed("/bucketa/key", nil) + zeroLength, http.StatusOK, []byte{}},
		{"signed PutObject, content-length: 0", signed("/bucketa/key", nil) + "content-length: 0\r\n\r\n", http.StatusOK, []byte{}},
		{"signed PutObject, Content-Length: 5", signed("/bucketa/key", nil) + "Content-Length: 5\r\n\r\nhello", http.StatusOK, []byte("hello")},
		{"signed PutObject, chunked", signed("/bucketa/key", nil) + chunked, http.StatusLengthRequired, nil},
		{"signed UploadPart, no length", signed("/bucketa/key?partNumber=1&uploadId=id", nil) + noLength, http.StatusLengthRequired, nil},
		{"signed UploadPart, Content-Length: 0", signed("/bucketa/key?partNumber=1&uploadId=id", nil) + zeroLength, http.StatusOK, []byte{}},
		{"signed CopyObject, no length", signed("/bucketa/key", map[string]string{"X-Amz-Copy-Source": "bucketa/src"}) + noLength, http.StatusOK, nil},
		{"presigned PutObject, no length", presign + noLength, http.StatusLengthRequired, nil},
		{"presigned PutObject, Content-Length: 0", presign + zeroLength, http.StatusOK, []byte{}},
		{"anonymous PutObject, no length", anonymous + noLength, http.StatusLengthRequired, nil},
		{"anonymous PutObject, Content-Length: 0", anonymous + zeroLength, http.StatusOK, []byte{}},
		{"anonymous PutObject, chunked", anonymous + chunked, http.StatusLengthRequired, nil},
		{"anonymous PutObject, aws-chunked", awsChunked, http.StatusOK, []byte("hello")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			received = nil
			status, body := serveRawRequest(t, srv.app, tt.raw)
			if status != tt.wantStatus {
				t.Fatalf("status %d, want %d: %s", status, tt.wantStatus, body)
			}
			if status == http.StatusLengthRequired && !strings.Contains(body, "<Code>MissingContentLength</Code>") {
				t.Errorf("error is not MissingContentLength: %s", body)
			}
			if (received == nil) != (tt.wantStored == nil) || string(received) != string(tt.wantStored) {
				t.Errorf("stored %q (nil: %t), want %q (nil: %t)", received, received == nil, tt.wantStored, tt.wantStored == nil)
			}
		})
	}
}
