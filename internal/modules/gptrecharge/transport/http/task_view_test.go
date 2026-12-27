package gpthttp

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"github.com/gin-gonic/gin"
)

type fakeOrderSummaryReader struct {
	summaries map[uint]OrderSummary
}

func (f *fakeOrderSummaryReader) GetOrderSummariesByIDs(ids []uint) (map[uint]OrderSummary, error) {
	return f.summaries, nil
}

func taskViewRouter(store AdminReadStore, summaries OrderSummaryReader) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewAdminHandler(store, summaries, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	router.GET("/gpt-recharge/orders/:id", handler.GetTask)
	return router
}

func TestTaskViewExposesPaidAtAndFollowUpMarker(t *testing.T) {
	parent := uint(1001)
	now := time.Now().UTC()
	cases := []struct {
		name       string
		status     gptdomain.Status
		paidAgo    time.Duration
		paidNil    bool
		wantFollow bool
		wantPaidAt bool
	}{
		{"awaiting_auth over 3h", gptdomain.StatusAwaitingAuth, 3*time.Hour + 30*time.Minute, false, true, true},
		{"awaiting_auth under 3h", gptdomain.StatusAwaitingAuth, time.Hour, false, false, true},
		{"awaiting_auth no paid_at", gptdomain.StatusAwaitingAuth, 0, true, false, false},
		{"queued over 3h not follow-up", gptdomain.StatusQueued, 5 * time.Hour, false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := &gptdomain.Task{ID: 42, ParentOrderID: &parent, Status: tc.status}
			store := &fakeAdminReadStore{task: task}
			summaries := map[uint]OrderSummary{}
			if !tc.paidNil {
				v := now.Add(-tc.paidAgo)
				summaries[parent] = OrderSummary{PaidAt: &v}
			}
			router := taskViewRouter(store, &fakeOrderSummaryReader{summaries: summaries})

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/orders/42", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			data := decodeAdminBody(t, rec)
			if got, _ := data["needs_follow_up"].(bool); got != tc.wantFollow {
				t.Fatalf("needs_follow_up=%v, want %v body=%s", got, tc.wantFollow, rec.Body.String())
			}
			if tc.wantPaidAt {
				if data["paid_at"] == nil {
					t.Fatalf("paid_at must be present, body=%s", rec.Body.String())
				}
			} else if data["paid_at"] != nil {
				t.Fatalf("paid_at must be null, body=%s", rec.Body.String())
			}
		})
	}
}
