// SPDX-License-Identifier: MPL-2.0

package main

import (
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/StephanMeijer/whatsapp-mcp/internal/config"
)

// The two allow flags take opposite values in each case, so swapping them fails too.
func TestServerOptions(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, inviteLinks := range []bool{true, false} {
		cfg := config.Config{
			ReadOnly:         true,
			AllowRecipients:  []string{"+31600000001"},
			MediaDir:         "/srv/media",
			EnableGroupAdmin: true,
			AllowInviteLinks: inviteLinks,
			AllowStatus:      !inviteLinks,
		}
		got := serverOptions(cfg, log)
		if !got.ReadOnly {
			t.Error("ReadOnly was not passed on")
		}
		if !slices.Equal(got.AllowRecipients, cfg.AllowRecipients) {
			t.Errorf("AllowRecipients = %v, want %v", got.AllowRecipients, cfg.AllowRecipients)
		}
		if got.Logger != log {
			t.Error("Logger is not the one passed in")
		}
		if got.MediaDir != cfg.MediaDir {
			t.Errorf("MediaDir = %q, want %q", got.MediaDir, cfg.MediaDir)
		}
		if !got.GroupAdmin {
			t.Error("GroupAdmin was not passed on")
		}
		if got.InviteLinks != inviteLinks {
			t.Errorf("InviteLinks = %v, want %v", got.InviteLinks, inviteLinks)
		}
		if got.AllowStatus != !inviteLinks {
			t.Errorf("AllowStatus = %v, want %v", got.AllowStatus, !inviteLinks)
		}
	}
}
