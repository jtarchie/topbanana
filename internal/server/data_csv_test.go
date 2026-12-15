package server

import (
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
)

// TestWriteSubmissionsCSV_NeutralisesFormulas: visitor text that a spreadsheet would run as a formula must arrive as text, header and key included.
func TestWriteSubmissionsCSV_NeutralisesFormulas(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	cols := []string{"=cmd", "message"}
	rows := []dataRow{{Key: "@key", Values: []string{`=HYPERLINK("http://x")`, "+cmd|calc!A0"}}, {Key: "k2", Values: []string{"-1+1", "\tTab"}}, {Key: "k3", Values: []string{"\rCR", "plain -1"}}}
	err := writeSubmissionsCSV(c, "s", cols, rows)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, rec := range records {
		for _, cell := range rec {
			if cell != "" && strings.ContainsRune("=+-@\t\r", rune(cell[0])) {
				t.Errorf("cell %q starts with a formula trigger", cell)
			}
		}
	}
	if records[3][2] != "plain -1" {
		t.Errorf("ordinary cell changed: %q", records[3][2])
	}
}
