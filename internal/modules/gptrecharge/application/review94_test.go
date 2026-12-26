package application_test

import (
	"context"
	a "github.com/dujiao-next/internal/modules/gptrecharge/application"
	c "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gs "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"testing"
	"time"
)

type reviewDelayedCards struct{ now *time.Time }

func (r reviewDelayedCards) ReservedRechargeCard(_ uint) (c.ReservedCard, error) {
	*r.now = r.now.Add(time.Minute)
	return c.ReservedCard{CardID: 19, SKUID: 29, CardKey: "PLUS-cdk-19"}, nil
}
func TestReview94ExpiredWhileLoadingCard(t *testing.T) {
	task, db, _, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	now := time.Now().UTC()
	if err := db.Model(task).Update("grant_expires_at", now.Add(10*time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	svc := a.NewSubmitService(a.SubmitOptions{Store: gs.New(db, testSubmitSecret), Merchant: m, Gate: &fakeSubmitGate{enabled: true, slot: true}, Cards: reviewDelayedCards{&now}, Alerts: alerts, Reader: &fakeSubmitSnapshotReader{}, Secret: testSubmitSecret, Now: func() time.Time { return now }})
	err := svc.Submit(context.Background(), task.ID, 0)
	if m.calls() != 0 {
		t.Errorf("merchant calls after expiry=%d err=%v", m.calls(), err)
	}
}
func TestReview94RecoverySameContact(t *testing.T) {
	db := setupAccessDB(t)
	svc := newAccessService(db, &fakeSnapshotReader{snapshots: map[uint]c.OrderSnapshot{}})
	contact := "buyer@example.test"
	source := seedAccessTask(t, db, seedTaskSpec{contact: contact, digest: "source", status: g.StatusAwaitingAuth, parentID: 501, childID: 601})
	owner := c.Actor{TenantID: source.TenantID, BrowserDigest: "source"}
	target := c.Actor{TenantID: source.TenantID, BrowserDigest: "target"}
	code, err := svc.IssueRecoveryCode(pid(source), owner)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.RecoverBound(contact, code, target)
	if err != nil || result.OrderID != 501 {
		t.Fatal("transfer", err)
	}
	other := seedAccessTask(t, db, seedTaskSpec{contact: contact, digest: "target", status: g.StatusAwaitingAuth, parentID: 502, childID: 602})
	if err := db.Model(other).Update("updated_at", time.Now().Add(time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	retry, err := svc.RecoverBound(contact, code, target)
	if err == nil && retry.OrderID != 501 {
		t.Errorf("same recovery code returned order %d instead of 501", retry.OrderID)
	}
}

func TestReview94ManualRequery(t *testing.T) {
	task, db, svc, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	m.accepted.CardKey = "PLUS-another"
	if err := svc.Submit(context.Background(), task.ID, 0); err == nil {
		t.Fatal("unexpected acceptance")
	}
	if reloadSubmitTask(t, db, task.ID).Status != g.StatusManualReview {
		t.Fatal("not in manual review")
	}
	poll := a.NewPollService(a.PollOptions{Store: gs.New(db, testSubmitSecret), Merchant: m, Gate: &fakeSubmitGate{enabled: true, slot: true}, Alerts: alerts})
	if err := poll.Requery(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("accepted UUID present in receipt but read-only query rejected: %v", err)
	}
}
