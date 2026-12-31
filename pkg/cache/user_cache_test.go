package cache

import (
	"context"
	"reflect"
	"testing"
)

func TestBatchFetch_AsksOnceForEveryMissingKey(t *testing.T) {
	var asked []string
	c := NewUserCache[string, string](func(v string) string { return v }, nil, nil,
		func(_ context.Context, keys []string) ([]string, error) {
			asked = append(asked, keys...)
			return keys, nil
		})
	c.Store("cached", "cached")
	res, err := c.BatchFetch(context.Background(), []string{"cached", "a", "b", "a"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("asked for %v, want %v", asked, want)
	}
	if len(res) != 3 {
		t.Errorf("got %v", res)
	}
}
