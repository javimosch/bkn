package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/javimosch/bkn/internal/access"
	"github.com/javimosch/bkn/internal/db"
	"github.com/javimosch/bkn/internal/store"
)

func TestStoreListPageValidation(t *testing.T) {
	t.Setenv("BKN_DATA", t.TempDir()+"/list.db")
	conn, err := db.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := store.New(conn)
	ref := store.Ref{NS: "t", Coll: "c"}
	for i := 0; i < 3; i++ {
		if _, err := st.Put(ref, "", map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	srv := &Server{st: st}
	get := func(q string) (int, map[string]any) {
		w := httptest.NewRecorder()
		srv.storeList(w, httptest.NewRequest(http.MethodGet, "/v1/store/t/c?"+q, nil), ref, access.Decision{})
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	for _, q := range []string{"limit=-1", "offset=-1", "limit=abc", "offset=x"} {
		if code, _ := get(q); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", q, code)
		}
	}
	code, body := get("limit=0")
	if code != 200 || body["count"] != float64(0) || body["total"] != float64(3) {
		t.Errorf("limit=0 = %d %v, want empty page with total 3", code, body)
	}
	if _, ok := body["warnings"].([]any); !ok {
		t.Errorf("warnings missing: %v", body)
	}
	_, body = get("order_by=nosuch")
	if w, _ := body["warnings"].([]any); len(w) != 1 || body["count"] != float64(3) {
		t.Errorf("unknown order_by body = %v, want 1 warning", body)
	}
	if code, body = get(""); code != 200 || body["count"] != float64(3) {
		t.Errorf("default list = %d %v", code, body)
	}
}
