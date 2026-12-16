package catalogstore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-rails/contentkit/internal/httpapi"
)

// The removed comma-separated types filter is refused, never ignored.
func TestEventsRefuseTypes(t *testing.T) {
	for _, query := range []string{"types=content.published", "type=content.published&types=content.published", "types="} {
		w := httptest.NewRecorder()
		(&Store{}).handleEvents(w, httptest.NewRequest(http.MethodGet, "/events?"+query, nil))
		var body httpapi.ErrorBody
		if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if w.Code != http.StatusBadRequest || body.Code != httpapi.CodeInvalidRequest || !strings.Contains(body.Error, "use type") {
			t.Fatalf("%s: %d %+v", query, w.Code, body)
		}
	}
}
