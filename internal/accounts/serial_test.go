package accounts

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/holll/cloudmove/internal/drive"
)

type resumableStub struct {
	drive.Driver
}

func (resumableStub) CanResumeDownload() bool { return true }
func (resumableStub) DownloadResume(context.Context, string, string) error {
	return nil
}

func TestSerialForwardsResume(t *testing.T) {
	s := &serial{d: resumableStub{}}
	if !s.CanResumeDownload() {
		t.Fatal("resume capability not visible")
	}
	if err := s.DownloadResume(t.Context(), "/a", "/tmp/a"); err != nil {
		t.Fatal(err)
	}
	s.disconnected.Store(true)
	if !s.CanResumeDownload() {
		t.Fatal("disconnect changed the local resume capability")
	}
	if err := s.DownloadResume(t.Context(), "/a", "/tmp/a"); !errors.Is(err, drive.ErrAuth) {
		t.Fatalf("disconnected resume = %v", err)
	}
	plain := &serial{d: struct{ drive.Driver }{}}
	if plain.CanResumeDownload() {
		t.Fatal("plain driver advertised resume")
	}
	if err := plain.DownloadResume(t.Context(), "/a", "/tmp/a"); err == nil || !strings.Contains(err.Error(), "不支持断点续传") {
		t.Fatalf("plain resume = %v", err)
	}
}
