package e2e

// How long an upload URL lasts (audit FILE-9), what a signed link lets a browser do
// with a file (FILE-8), and who may keep a copy of a download (FILE-7).
//
//	go test ./e2e/ -run TestFileLinks

import (
	"net/http"
	"testing"
	"time"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

type LinkDoc struct {
	maniflex.BaseModel
	Any     string            `json:"any"     db:"any_file" mfx:"file,file_acl:signed"`
	Image   string            `json:"image"   db:"image"    mfx:"file,file_acl:signed,accept:image/*"`
	Mixed   string            `json:"mixed"   db:"mixed"    mfx:"file,file_acl:public,accept:image/png|text/html"`
	Safe    string            `json:"safe"    db:"safe"     mfx:"file,file_acl:signed,accept:image/png|application/pdf"`
	SafePub string            `json:"safe_pub" db:"safe_pub" mfx:"file,file_acl:public,accept:text/plain"`
	List    maniflex.FileKeys `json:"list"    db:"list"     mfx:"file,file_acl:signed"`
	Safes   maniflex.FileKeys `json:"safes"   db:"safes"    mfx:"file,file_acl:signed,accept:image/png"`
	Private string            `json:"private" db:"private"  mfx:"file"`
	Direct  string            `json:"direct"  db:"direct"   mfx:"file,upload:presigned"`
}

func TestFileLinks_UploadURLLifetime(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ upload, signed, want time.Duration }{
		"default":                  {0, 0, time.Hour},
		"follows SignedURLTTL":     {0, 10 * time.Minute, 10 * time.Minute},
		"but not beyond an hour":   {0, 24 * time.Hour, time.Hour},
		"its own":                  {5 * time.Minute, 24 * time.Hour, 5 * time.Minute},
		"its own, beyond an hour":  {3 * time.Hour, 0, 3 * time.Hour},
		"its own, above SignedURL": {30 * time.Minute, time.Minute, 30 * time.Minute},
	} {
		srv := testutil.NewServer(t, testutil.Options{Models: []any{LinkDoc{}}, FilesConfig: &maniflex.FilesConfig{
			Storage: testutil.NewMemoryStorage(), SignedURLTTL: c.signed, PresignUploadTTL: c.upload,
		}})
		resp := srv.POST("/link_docs/direct/upload-url", map[string]any{"filename": "a.png", "content_type": "image/png"})
		resp.AssertStatus(http.StatusOK)
		expires, err := time.Parse(time.RFC3339, testutil.Field(t, resp.Data(), "expires_at"))
		if got := time.Until(expires); err != nil || got > c.want || got < c.want-time.Minute/2 {
			t.Errorf("%s: lasts %v, error %v; want %v", name, got, err, c.want)
		}
	}
}
