package network

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openimsdk/openim-sdk-core/v3/pkg/ccontext"
	"github.com/openimsdk/openim-sdk-core/v3/sdk_struct"
	"github.com/openimsdk/tools/log"
)

// captureLogs returns a function that reads everything logged since the call.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	dir := t.TempDir()
	if err := log.InitLoggerFromConfig("test", "test", "", "", log.LevelDebug, false, false, dir, 1, 24, "", false); err != nil {
		t.Fatal(err)
	}
	return func() string {
		log.Flush()
		files, err := filepath.Glob(filepath.Join(dir, "test.*"))
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			sb.Write(data)
		}
		return sb.String()
	}
}

func TestApiPost_TokenIsSentButNotLogged(t *testing.T) {
	const token = "secret-token"
	var received string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r.Header.Get("token")
		_, _ = w.Write([]byte(`{"errCode":0}`))
	}))
	defer srv.Close()

	logs := captureLogs(t)
	conf := &ccontext.GlobalConfig{UserID: "u1", Token: token, IMConfig: &sdk_struct.IMConfig{ApiAddr: srv.URL}}
	ctx := ccontext.WithOperationID(ccontext.WithInfo(context.Background(), conf), "op1")
	if err := ApiPost(ctx, "/visible/api", map[string]any{"userID": "u1"}, nil); err != nil {
		t.Fatal(err)
	}
	if received != token {
		t.Fatalf("server received token %q", received)
	}
	got := logs()
	if strings.Contains(got, token) {
		t.Fatalf("token is in the log:\n%s", got)
	}
	if !strings.Contains(got, "/visible/api") {
		t.Fatalf("request is not logged:\n%s", got)
	}
}
