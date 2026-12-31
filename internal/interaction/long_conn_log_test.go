package interaction

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openimsdk/openim-sdk-core/v3/open_im_sdk_callback"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/ccontext"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/common"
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

type ignoreConnListener struct {
	open_im_sdk_callback.OnConnListener
}

func (ignoreConnListener) OnConnecting()                 {}
func (ignoreConnListener) OnConnectFailed(int32, string) {}

func TestReConn_TokenIsSentButNotLogged(t *testing.T) {
	const token = "secret-token"
	var received map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("v"))
		if err == nil {
			err = json.Unmarshal(data, &received)
		}
		if err != nil {
			t.Error(err)
		}
		// Refuse the connection, only the request matters here.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("refused"))
	}))
	defer srv.Close()

	logs := captureLogs(t)
	conf := &ccontext.GlobalConfig{UserID: "u1", Token: token, IMConfig: &sdk_struct.IMConfig{WsAddr: strings.Replace(srv.URL, "http", "ws", 1)}}
	ctx := ccontext.WithOperationID(ccontext.WithInfo(context.Background(), conf), "op1")
	mgr := NewLongConnMgr(ctx, nil, make(chan common.Cmd2Value, 1), make(chan common.Cmd2Value, 1))
	mgr.SetListener(func() open_im_sdk_callback.OnConnListener { return ignoreConnListener{} })
	var num int
	if _, err := mgr.reConn(ctx, &num); err == nil {
		t.Fatal("the server refused the connection")
	}
	if received["token"] != token || received["userID"] != "u1" {
		t.Fatalf("server received %v", received)
	}
	got := logs()
	if strings.Contains(got, token) {
		t.Fatalf("token is in the log:\n%s", got)
	}
	if !strings.Contains(got, "conn start") {
		t.Fatalf("connection is not logged:\n%s", got)
	}
}
