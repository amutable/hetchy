package dirstore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/dirstore"
	"github.com/amutable/hetchy/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	s, err := dirstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.Run(t, func(t *testing.T) (store.Store, string) { return s, "test/" })
}

// No key reaches outside the directory.
func TestKeysStayInside(t *testing.T) {
	s, err := dirstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"../x", "a/../../x", "/x", "", "a/"} {
		if _, err := s.Put(context.Background(), key, strings.NewReader("x"), store.Condition{}); err == nil {
			t.Errorf("wrote %q", key)
		}
	}
}
