package open_im_sdk

import (
	"reflect"
	"runtime"
	"testing"
)

func TestArgsForLog(t *testing.T) {
	// The same way the callers get the name.
	name := func(fn any) string { return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name() }
	u := &UserContext{}

	args := []any{"u1", "secret-token"}
	if got, want := argsForLog(name(u.Login), args), []any{"u1", "***"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if args[1] != "secret-token" {
		t.Fatal("the arguments of the call must not change")
	}
	if got := argsForLog(name(u.SetAppBackgroundStatus), []any{true}); !reflect.DeepEqual(got, []any{true}) {
		t.Fatalf("other calls must be logged as they are, got %v", got)
	}
}
