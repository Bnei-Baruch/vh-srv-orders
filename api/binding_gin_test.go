package api

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// gin as the oracle for binding_golden_test.go: records testdata/binding.golden.
// Deleted with gin; the golden file stays.

func bindGin(bc bindingCase) (any, error, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = bc.request()
	dst := bc.target.new()
	var err error
	switch bc.target.mode {
	case "json":
		err = c.ShouldBindJSON(dst)
	case "bind":
		err = c.Bind(dst)
		c.Writer.WriteHeaderNow()
	}
	return dst, err, w
}

func TestBindingGoldenFromGin(t *testing.T) {
	var blocks []string
	for _, bc := range bindingCases() {
		dst, err, w := bindGin(bc)
		blocks = append(blocks, bindingOutcome(bc, dst, err, w))
	}
	got := strings.Join(blocks, "\n\n") + "\n"
	if *updateSnapshot {
		if err := os.WriteFile("testdata/binding.golden", []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	golden := readBindingGolden(t)
	for i, bc := range bindingCases() {
		if golden[bc.String()] != blocks[i] {
			t.Errorf("gin no longer matches testdata/binding.golden:\n--- golden\n%s\n--- gin\n%s", golden[bc.String()], blocks[i])
		}
	}
}
