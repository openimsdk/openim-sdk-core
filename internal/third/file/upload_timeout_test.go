//go:build !(js && wasm)

package file

import (
	"net/http"
	"testing"
	"time"

	"github.com/openimsdk/openim-sdk-core/v3/pkg/network"
)

func TestMultipart_SlowPartOutlivesTheRequestTimeout(t *testing.T) {
	f := newMultipartFixture(t, 32*1024, 64*1024)
	original := network.GetHttpClient()
	network.SetHttpClient(&http.Client{Timeout: 200 * time.Millisecond})
	defer network.SetHttpClient(original)
	time.AfterFunc(600*time.Millisecond, func() { f.release <- struct{}{}; f.release <- struct{}{} })
	if _, err := f.uploader.UploadFile(f.ctx, f.request, nil); err != nil {
		t.Fatal(err)
	}
}
