package e2e

// Audit FILE-11: a LocalStorage link left out Config.PathPrefix, so it led nowhere,
// and a key with a "?", "#" or "%" in it broke the link.
//
//	go test ./e2e/ -run TestLocalLinks

import (
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/storage"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

type LocalLink struct {
	maniflex.BaseModel
	File  string            `json:"file"  db:"file"  mfx:"file,file_acl:public"`
	Files maniflex.FileKeys `json:"files" db:"files" mfx:"file,file_acl:public"`
}

func TestLocalLinks_LeadToTheFile(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"", "/v1/app"} {
		for _, name := range []string{"plain.txt", "a b.txt", "a?b=1.txt", "a#b.txt", "100%.txt", "a%2Fb.txt", "é+&.txt", "x//y.txt"} {
			local, err := storage.NewLocalStorage(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = local.Close() })
			srv := testutil.NewServer(t, testutil.Options{
				Models: []any{LocalLink{}}, PathPrefix: prefix,
				FilesConfig: &maniflex.FilesConfig{
					Storage: local, MountEndpoints: true,
					KeyGen: func(*maniflex.ServerContext, *multipart.FileHeader) string { return "dir/" + name },
				},
			})
			up := testutil.FileUpload{Filename: "f.txt", ContentType: "text/plain", Body: []byte("body of " + name)}
			key := testutil.Field(t, srv.POSTMultipart("/files", nil, map[string]testutil.FileUpload{"file": up}).Data(), "key")
			doc := srv.POST("/local_links", map[string]any{"file": key, "files": []string{key}})
			doc.AssertStatus(http.StatusCreated)

			api, _ := url.Parse(srv.APIPath("/local_links"))
			direct, err := local.URL(t.Context(), key, maniflex.PresignURLOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for _, link := range []string{doc.Data()["file"].(string), doc.Data()["files"].([]any)[0].(string), direct} {
				ref, err := url.Parse(link)
				if err != nil {
					t.Errorf("prefix %q, key %q: link %q: %v", prefix, key, link, err)
					continue
				}
				resp, err := http.Get(api.ResolveReference(ref).String())
				if err != nil {
					t.Fatal(err)
				}
				var b strings.Builder
				_ = resp.Write(&b)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK || !strings.Contains(b.String(), string(up.Body)) {
					t.Errorf("prefix %q, key %q: link %q answers %d", prefix, key, link, resp.StatusCode)
				}
			}
		}
	}
}
