package s3

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/xaleel/maniflex"
)

// presignedPolicy mints an upload offline and returns its form fields and the
// conditions of the policy they carry.
func presignedPolicy(t *testing.T, opts maniflex.PresignUploadOptions) (map[string]string, []string) {
	t.Helper()
	store, err := New(context.Background(), Config{Bucket: "b", Region: "us-east-1", AWSConfig: &awsv2.Config{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("AK", "SK", ""),
	}})
	if err != nil {
		t.Fatal(err)
	}
	up, err := store.PresignUpload(context.Background(), "k", opts)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(up.Fields["policy"])
	if err != nil {
		t.Fatal(err)
	}
	var policy struct{ Conditions []json.RawMessage }
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	var conditions []string
	for _, c := range policy.Conditions {
		conditions = append(conditions, string(c))
	}
	return up.Fields, conditions
}

// Audit FILE-5: the declared type was checked against the field's accept list and
// then dropped, so the upload could be of any type, and S3 stored it as
// binary/octet-stream.
func TestPresignUpload_BindsTheContentType(t *testing.T) {
	fields, conditions := presignedPolicy(t, maniflex.PresignUploadOptions{
		TTL: time.Minute, MaxSize: 10, ContentType: "video/mp4",
	})
	if got := fields["Content-Type"]; got != "video/mp4" {
		t.Errorf("Content-Type form field = %q, want video/mp4", got)
	}
	for _, want := range []string{`["eq","$Content-Type","video/mp4"]`, `["content-length-range",0,10]`} {
		if !slices.Contains(conditions, want) {
			t.Errorf("policy lacks %s: %v", want, conditions)
		}
	}

	fields, _ = presignedPolicy(t, maniflex.PresignUploadOptions{TTL: time.Minute})
	if v, ok := fields["Content-Type"]; ok {
		t.Errorf("Content-Type form field = %q with no declared type, want none", v)
	}
}
