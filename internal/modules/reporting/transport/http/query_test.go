package reportinghttp

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestParseQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	request := httptest.NewRequest("GET", "/?range=custom&from=2026-07-01T00:00:00Z&to=2026-07-02T00:00:00Z&tz=UTC&force_refresh=true", nil)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = request

	query, err := ParseQuery(context)
	if err != nil {
		t.Fatalf("parse reporting query: %v", err)
	}
	if query.Range != "custom" || query.From == nil || query.To == nil || query.Timezone != "UTC" || !query.ForceRefresh {
		t.Fatalf("unexpected query: %+v", query)
	}
	if query.IncludeTestOrders {
		t.Fatalf("include_test_orders must default to false, got %+v", query)
	}
}

func TestParseQueryIncludeTestOrders(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "absent defaults false", raw: "", want: false},
		{name: "true", raw: "include_test_orders=true", want: true},
		{name: "1 accepted like other bool params", raw: "include_test_orders=1", want: true},
		{name: "false", raw: "include_test_orders=false", want: false},
		{name: "0", raw: "include_test_orders=0", want: false},
		{name: "case insensitive", raw: "include_test_orders=TRUE", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			req := httptest.NewRequest("GET", "/?"+tc.raw, nil)
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = req

			query, err := ParseQuery(ctx)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if query.IncludeTestOrders != tc.want {
				t.Fatalf("IncludeTestOrders = %v, want %v", query.IncludeTestOrders, tc.want)
			}
		})
	}
}

func TestParseQueryInvalidIncludeTestOrders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest("GET", "/?include_test_orders=maybe", nil)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = req

	if _, err := ParseQuery(ctx); err == nil {
		t.Fatal("invalid include_test_orders must return error")
	}
}
