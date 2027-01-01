package e2e

// Audit FILE-4: a key is bound to the principal it was minted for, but only a
// record that named it was checked. DELETE /files/{key} removed anyone's file for
// whoever had its key, and keys are in every URL the API hands out.
//
//	go test ./e2e/ -run TestFileRouteScope

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/storage"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

func TestFileRouteScope(t *testing.T) {
	t.Parallel()
	for _, scopedReads := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "ScopedReads"}[scopedReads], func(t *testing.T) {
			t.Parallel()
			local, err := storage.NewLocalStorage(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			srv := testutil.NewServer(t, testutil.Options{
				Models:     []any{Vault{}},
				Middleware: func(s *maniflex.Server) { s.Pipeline.Auth.Register(tenantAuthMW) },
				FilesConfig: &maniflex.FilesConfig{
					Storage: local, MountEndpoints: true, ScopedReads: scopedReads,
					BeforeMiddlewares: []maniflex.MiddlewareFunc{tenantAuthMW},
				},
			})
			upload := func(headers map[string]string) string {
				t.Helper()
				resp := srv.POSTMultipart("/files", nil, map[string]testutil.FileUpload{
					"file": {Filename: "a.txt", ContentType: "text/plain", Body: []byte("theirs")},
				}, headers)
				resp.AssertStatus(http.StatusCreated)
				return testutil.Field(t, resp.Data(), "key")
			}
			read := func(key, tenant string) int {
				t.Helper()
				return srv.GETRawWithHeaders("/files/"+url.PathEscape(key), asTenant(tenant)).Status
			}
			foreignRead := http.StatusOK
			if scopedReads {
				foreignRead = http.StatusNotFound
			}

			key := upload(asTenant("a"))
			if !strings.HasPrefix(key, "mfxs1/") {
				t.Fatalf("key %q is not scoped", key)
			}
			missing := srv.DELETE("/files/"+url.PathEscape(key+"x"), asTenant("b"))
			for name, k := range map[string]string{
				"as minted": key, "dot": "./" + key, "double slash": strings.Replace(key, "/", "//", 1),
				"parent": "x/../" + key, "upper case": strings.Replace(key, "mfxs1", "MFXS1", 1),
			} {
				for _, tenant := range []string{"b", ""} {
					got := srv.DELETE("/files/"+url.PathEscape(k), asTenant(tenant))
					got.AssertStatus(http.StatusNotFound)
					// Indistinguishable from a key that does not exist.
					if got.ErrorCode() != missing.ErrorCode() {
						t.Errorf("%s: code %s, want the one for a missing file, %s", name, got.ErrorCode(), missing.ErrorCode())
					}
					if scopedReads && read(k, tenant) != http.StatusNotFound {
						t.Errorf("%s: tenant %q read it", name, tenant)
					}
				}
			}
			// A record cannot name it under another spelling either.
			for _, k := range []string{key, "./" + key, strings.Replace(key, "/", "//", 1), "x/../" + key} {
				srv.POST("/vaults", map[string]any{"title": "x", "file": k}, asTenant("b")).AssertStatus(http.StatusForbidden)
			}
			if got := read(key, "a"); got != http.StatusOK {
				t.Errorf("the owner's read: %d, want 200", got)
			}
			if got := read(key, "b"); got != foreignRead {
				t.Errorf("another tenant's read: %d, want %d", got, foreignRead)
			}
			srv.DELETE("/files/"+url.PathEscape(key), asTenant("a")).AssertStatus(http.StatusNoContent)

			// A key minted for nobody stays anybody's.
			open := upload(nil)
			if got := read(open, "b"); got != http.StatusOK {
				t.Errorf("reading an unscoped key: %d, want 200", got)
			}
			srv.DELETE("/files/"+url.PathEscape(open), asTenant("b")).AssertStatus(http.StatusNoContent)
		})
	}
}
