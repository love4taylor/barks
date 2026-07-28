package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"barks/internal/bark"
	"barks/sources"
)

type recordingPusher struct {
	pushes []string
}

func (p *recordingPusher) PushContext(_ context.Context, params bark.PushParams) error {
	p.pushes = append(p.pushes, params.Subtitle)
	return nil
}

type acknowledgingSource struct {
	notifications   []sources.Notification
	acknowledgments []string
	ackErr          error
	cancel          context.CancelFunc
	fetches         int
}

func (s *acknowledgingSource) Name() string { return "test" }

func (s *acknowledgingSource) Interval() time.Duration { return 0 }
func (s *acknowledgingSource) Fetch(ctx context.Context) ([]sources.Notification, error) {
	s.fetches++
	if s.fetches > 1 {
		s.cancel()
		return nil, ctx.Err()
	}
	return s.notifications, nil
}
func (s *acknowledgingSource) Acknowledge(notification sources.Notification) error {
	s.acknowledgments = append(s.acknowledgments, notification.Subtitle)
	return s.ackErr
}

func runSourceOnce(source sources.Source, pusher barkPusher) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if acknowledging, ok := source.(*acknowledgingSource); ok {
		acknowledging.cancel = cancel
	}
	var waitGroup sync.WaitGroup
	waitGroup.Add(1)
	runSource(ctx, source, pusher, &waitGroup)
}

func TestRunSourceAcknowledgesSuccessfulPushes(t *testing.T) {
	source := &acknowledgingSource{
		notifications: []sources.Notification{{Subtitle: "first"}, {Subtitle: "second"}},
	}
	pusher := &recordingPusher{}

	runSourceOnce(source, pusher)

	if len(pusher.pushes) != 2 {
		t.Fatalf("pushes = %v, want two notifications", pusher.pushes)
	}
	if len(source.acknowledgments) != 2 {
		t.Fatalf("acknowledgments = %v, want two notifications", source.acknowledgments)
	}
}

func TestRunSourceStopsBatchOnAcknowledgeFailure(t *testing.T) {
	source := &acknowledgingSource{
		notifications: []sources.Notification{{Subtitle: "first"}, {Subtitle: "second"}},
		ackErr:        errors.New("store unavailable"),
	}
	pusher := &recordingPusher{}

	runSourceOnce(source, pusher)

	if len(pusher.pushes) != 1 || pusher.pushes[0] != "first" {
		t.Fatalf("pushes = %v, want only first notification", pusher.pushes)
	}
	if len(source.acknowledgments) != 1 {
		t.Fatalf("acknowledgments = %v, want one attempt", source.acknowledgments)
	}
}

type cancelingPusher struct {
	cancel context.CancelFunc
	calls  int
}

func (p *cancelingPusher) PushContext(_ context.Context, _ bark.PushParams) error {
	p.calls++
	p.cancel()
	return errors.New("temporary failure")
}

func TestPushNotificationStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pusher := &cancelingPusher{cancel: cancel}

	err := pushNotification(ctx, pusher, sources.Notification{Subtitle: "test"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pushNotification error = %v, want context.Canceled", err)
	}
	if pusher.calls != 1 {
		t.Fatalf("push calls = %d, want 1", pusher.calls)
	}
}
