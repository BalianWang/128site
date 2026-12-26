package application

import (
	rc "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"testing"
	"time"
)

func TestReviewClock(t *testing.T) {
	type fake struct{ rc.Store }
	s := NewService(Options{Store: &fake{}})
	a := s.now()
	time.Sleep(10 * time.Millisecond)
	if !s.now().After(a) {
		t.Fatalf("elapsed=%v", s.now().Sub(a))
	}
}
