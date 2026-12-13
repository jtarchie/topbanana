package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
)

// Audit: the Pre middleware read up to 10 MiB of any urlencoded POST before routing, auth or route body limits.
func TestMethodOverride_DoesNotReadOversizedBodies(t *testing.T) {
	big := "_method=DELETE&pad=" + strings.Repeat("a", maxOverrideBodyBytes)
	var gotMethod string
	var gotBody int
	h := methodOverrideMiddleware()(func(c *echo.Context) error {
		gotMethod = c.Request().Method
		b, _ := io.ReadAll(c.Request().Body)
		gotBody = len(b)
		return nil
	})
	req := httptest.NewRequest(http.MethodPost, "/apps/x", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	err := h(echo.New().NewContext(req, httptest.NewRecorder()))
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("oversized body was parsed for _method: method %s", gotMethod)
	}
	if gotBody != len(big) {
		t.Errorf("downstream saw %d bytes, want the untouched %d", gotBody, len(big))
	}

	small := "_method=DELETE"
	req = httptest.NewRequest(http.MethodPost, "/apps/x", strings.NewReader(small))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_ = h(echo.New().NewContext(req, httptest.NewRecorder()))
	if gotMethod != http.MethodDelete {
		t.Errorf("small form override lost: %s", gotMethod)
	}
}
