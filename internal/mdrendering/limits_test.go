package mdrendering

import (
	"bytes"
	"sync"
	"testing"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/renderer/html"
)

type sentinelExtender struct {
	called bool
}

func (s *sentinelExtender) Extend(goldmark.Markdown) {
	s.called = true
}

func TestConvert_DoesNotMutateCallerOptions(t *testing.T) {
	t.Parallel()

	t.Run("preserves spare capacity in caller slice", func(t *testing.T) {
		t.Parallel()

		sentinel := &sentinelExtender{}
		backing := []goldmark.Option{
			goldmark.WithRendererOptions(html.WithHardWraps()),
			goldmark.WithExtensions(sentinel),
		}
		opts := backing[:1]

		page, err := Convert([]byte("a\nb\n"), LimitsFor(1024), opts...)
		if err != nil {
			t.Fatalf("Convert() returned unexpected error: %v", err)
		}
		if !bytes.Contains(page, []byte("<br>")) {
			t.Errorf("Convert() output = %q, want hard line break %q", page, "<br>")
		}

		goldmark.New(backing[1])
		if !sentinel.called {
			t.Errorf("Convert() overwrote caller options backing array at index 1")
		}
	})

	t.Run("safe under concurrent calls sharing options with spare capacity", func(t *testing.T) {
		t.Parallel()

		backing := make([]goldmark.Option, 1, 4)
		backing[0] = goldmark.WithRendererOptions(html.WithHardWraps())
		opts := backing[:1]

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				page, err := Convert([]byte("a\nb\n"), LimitsFor(1024), opts...)
				if err != nil {
					t.Errorf("Convert() returned unexpected error: %v", err)
					return
				}
				if !bytes.Contains(page, []byte("<br>")) {
					t.Errorf("Convert() output = %q, want hard line break %q", page, "<br>")
				}
			})
		}
		wg.Wait()
	})
}
