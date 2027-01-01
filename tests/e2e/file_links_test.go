package e2e

// How long an upload URL lasts (audit FILE-9), what a signed link lets a browser do
// with a file (FILE-8), and who may keep a copy of a download (FILE-7).
//
//	go test ./e2e/ -run TestFileLinks

import (
	"context"
	"net/http"
	"net/url"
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

// linkStorage answers URL with the options it was given.
type linkStorage struct{ *testutil.MemoryStorage }

func (linkStorage) URL(_ context.Context, key string, o maniflex.PresignURLOptions) (string, error) {
	return "https://s.test/" + key + "?disposition=" + url.QueryEscape(o.ContentDisposition()) + "&ttl=" + o.TTL.String(), nil
}

func TestFileLinks_OnlySafeTypesOpenInTheBrowser(t *testing.T) {
	t.Parallel()
	store := testutil.NewMemoryStorage()
	srv := testutil.NewServer(t, testutil.Options{Models: []any{LinkDoc{}}, FileStorage: linkStorage{store}})
	png := testutil.FileUpload{Filename: "a.png", ContentType: "image/png", Body: []byte("x")}
	key := testutil.Field(t, srv.POSTMultipart("/files", nil, map[string]testutil.FileUpload{"file": png}).Data(), "key")
	txt := testutil.FileUpload{Filename: "a.txt", ContentType: "text/plain", Body: []byte("x")}
	txtKey := testutil.Field(t, srv.POSTMultipart("/files", nil, map[string]testutil.FileUpload{"file": txt}).Data(), "key")
	doc := srv.POST("/link_docs", map[string]any{
		"any": key, "image": key, "mixed": key, "safe": key, "safe_pub": txtKey,
		"list": []string{key, key}, "safes": []string{key}, "private": key, "direct": key,
	})
	doc.AssertStatus(http.StatusCreated)
	data := srv.GET("/link_docs/" + doc.ID()).Data()
	check := func(name string, link any, disposition, ttl string) {
		t.Helper()
		u, err := url.Parse(link.(string))
		if err != nil || u.Host != "s.test" {
			t.Fatalf("%s is not a link: %v", name, link)
		}
		if got := u.Query().Get("disposition"); got != disposition {
			t.Errorf("%s: disposition %q, want %q", name, got, disposition)
		}
		if got := u.Query().Get("ttl"); got != ttl {
			t.Errorf("%s: ttl %s, want %s", name, got, ttl)
		}
	}
	check("any", data["any"], "attachment", "1h0m0s")
	check("image", data["image"], "attachment", "1h0m0s")
	check("mixed", data["mixed"], "attachment", "0s")
	check("safe", data["safe"], "", "1h0m0s")
	check("safe_pub", data["safe_pub"], "", "0s")
	for _, link := range data["list"].([]any) {
		check("list", link, "attachment", "1h0m0s")
	}
	check("safes", data["safes"].([]any)[0], "", "1h0m0s")
}

func TestFileLinks_DownloadsStayOutOfSharedCaches(t *testing.T) {
	t.Parallel()
	setCache := func(ctx *maniflex.ServerContext, next func() error) error {
		if v := ctx.Request.Header.Get("X-Cache"); v != "" {
			ctx.Writer.Header().Set("Cache-Control", v)
		}
		return next()
	}
	srv := testutil.NewServer(t, testutil.Options{
		Models: []any{LinkDoc{}}, FileStorage: testutil.NewMemoryStorage(),
		FileMiddleware: []maniflex.MiddlewareFunc{setCache},
		Middleware:     func(s *maniflex.Server) { s.Pipeline.Auth.Register(setCache) },
	})
	up := testutil.FileUpload{Filename: "a.png", ContentType: "image/png", Body: []byte("0123456789")}
	key := testutil.Field(t, srv.POSTMultipart("/files", nil, map[string]testutil.FileUpload{"file": up}).Data(), "key")
	id := srv.MustID(srv.POST("/link_docs", map[string]any{"private": key}))
	for path, want := range map[string]string{
		"/files/" + url.PathEscape(key): "private", "/link_docs/" + id + "/private": "private, no-store",
	} {
		for _, rng := range []string{"", "bytes=0-3"} {
			for _, own := range []string{"", "public, max-age=60"} {
				h := map[string]string{"X-Cache": own}
				status := http.StatusOK
				if rng != "" {
					h["Range"], status = rng, http.StatusPartialContent
				}
				resp := srv.GETRawWithHeaders(path, h)
				if resp.Status != status {
					t.Fatalf("%s %q: status %d, want %d", path, rng, resp.Status, status)
				}
				expect := want
				if own != "" {
					expect = own
				}
				if got := resp.Header.Get("Cache-Control"); got != expect {
					t.Errorf("%s, range %q, middleware set %q: Cache-Control %q, want %q", path, rng, own, got, expect)
				}
			}
		}
	}
}
