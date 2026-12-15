package build

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestOptimizeCSS_SkipsOverCapInput: past the total-input cap the compile must not run, and the site keeps the stylesheet it had.
func TestOptimizeCSS_SkipsOverCapInput(t *testing.T) {
	st := minioStoreForBuild(t)
	ctx := context.Background()
	slug := buildSlug(t)
	cleanupSlug(t, st, slug)

	err := st.Write(ctx, slug, "app.css", "/* previous */", "text/css; charset=utf-8", nil)
	if err != nil {
		t.Fatalf("seed css: %v", err)
	}
	page := strings.Repeat("x", 256*1024)
	for i := 0; i*len(page) <= cssCompileMaxInputBytes; i++ {
		err = st.Write(ctx, slug, fmt.Sprintf("p%d.html", i), page, "text/html; charset=utf-8", nil)
		if err != nil {
			t.Fatalf("seed page: %v", err)
		}
	}

	svc := NewWithConfig(Config{Store: st, TailwindCLI: writeStubCLI(t, false)})
	svc.OptimizeCSS(ctx, slug)

	css, err := st.Read(ctx, slug, "app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	if css.Content != "/* previous */" {
		t.Errorf("over-cap site was compiled: app.css = %q", css.Content)
	}
}
