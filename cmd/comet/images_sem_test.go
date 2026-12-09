package main

import (
	"context"
	"testing"
	"time"
)

// fillImgSem takes every slot of imgSem, as two requests busy shrinking
// large images would, until the test ends.
func fillImgSem(t *testing.T) {
	t.Helper()
	for i := 0; i < cap(imgSem); i++ {
		select {
		case imgSem <- struct{}{}:
		case <-time.After(5 * time.Second):
			t.Fatal("imgSem held by someone else")
		}
	}
	t.Cleanup(func() {
		for i := 0; i < cap(imgSem); i++ {
			<-imgSem
		}
	})
}

// fitWithin runs fitImagesIf and fails the test if it does not return in time.
func fitWithin(t *testing.T, s *server, ctx context.Context, body []byte, d time.Duration) []byte {
	t.Helper()
	done := make(chan []byte, 1)
	go func() {
		var out []byte
		if es := s.fitImagesIf(ctx, epChat, body, true); es != nil {
			out = applyEdits(body, es, nil)
		}
		done <- out
	}()
	select {
	case out := <-done:
		return out
	case <-time.After(d):
		t.Fatalf("fitImagesIf still waiting after %v", d)
		return nil
	}
}

func imgSemServer(limit int64) *server {
	return &server{cfg: &Config{ImageShrink: true, ImageTrim: true, ImageMaxSide: 512, ChatUpstreamMax: limit}, stats: newStats()}
}

// A request with a small image, which needs nothing done, is not held up
// while other requests hold every slot of imgSem.
func TestFitImagesSmallImageNotQueued(t *testing.T) {
	fillImgSem(t)
	s := imgSemServer(5 << 20)
	body := []byte(chatImageBody(plainPNG(t, 64, 48)))
	if out := fitWithin(t, s, context.Background(), body, 5*time.Second); out != nil {
		t.Fatalf("changed: %s", out)
	}
	// over the body limit, but the image is too small to be worth shrinking:
	// trimmed without decoding anything
	small := imgSemServer(int64(len(body) - 1))
	out := fitWithin(t, small, context.Background(), body, 5*time.Second)
	if out == nil || small.stats.imagesTrimmed.Load() != 1 {
		t.Fatalf("not trimmed: %s", out)
	}
}

// A request that must decode waits for a slot; if its context ends while it
// waits, nothing changes and nothing is counted.
func TestFitImagesWaitCanceled(t *testing.T) {
	img := noisePNG(t, 400, 400, 7311) // about 640 KB, not in the cache
	body := []byte(chatImageBody(img))
	fillImgSem(t)
	s := imgSemServer(int64(len(body) - 1))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if out := fitWithin(t, s, ctx, body, 10*time.Second); out != nil {
		t.Fatal("changed after giving up on imgSem")
	}
	if s.stats.imagesShrunk.Load() != 0 || s.stats.imagesTrimmed.Load() != 0 {
		t.Fatalf("counted: shrunk %d trimmed %d", s.stats.imagesShrunk.Load(), s.stats.imagesTrimmed.Load())
	}
}

// Once an image's result is cached, a later turn with the same image needs
// no slot either.
func TestFitImagesCachedNotQueued(t *testing.T) {
	img := noisePNG(t, 400, 400, 7312)
	body := []byte(chatImageBody(img))
	s := imgSemServer(int64(len(body) - 1))
	first := fitWithin(t, s, context.Background(), body, 60*time.Second)
	if first == nil || s.stats.imagesShrunk.Load() != 1 {
		t.Fatalf("not shrunk: %d", s.stats.imagesShrunk.Load())
	}
	fillImgSem(t)
	again := fitWithin(t, s, context.Background(), body, 5*time.Second)
	if string(again) != string(first) {
		t.Fatal("a cached result came out different")
	}
}
