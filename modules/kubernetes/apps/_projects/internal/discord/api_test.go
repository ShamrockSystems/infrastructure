// Tests for the recording fake and interface wiring.

package discord

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestFakeDiscordAPIRecordsCalls(t *testing.T) {
	f := &fakeDiscordAPI{}

	thread, err := f.ThreadStart("board-1", "INFRA-38 · test", discordgo.ChannelTypeGuildPublicThread, 10080)
	if err != nil {
		t.Fatalf("ThreadStart: %v", err)
	}
	if thread.ID == "" || thread.ParentID != "board-1" || thread.ThreadMetadata.AutoArchiveDuration != 10080 {
		t.Fatalf("unexpected fake thread: %+v", thread)
	}
	calls := f.callsTo("ThreadStart")
	if len(calls) != 1 {
		t.Fatalf("got %d ThreadStart calls, want 1", len(calls))
	}
	if got := calls[0].Args["name"]; got != "INFRA-38 · test" {
		t.Fatalf("recorded name = %v", got)
	}
	if got := calls[0].Args["archiveDuration"]; got != 10080 {
		t.Fatalf("recorded archiveDuration = %v", got)
	}

	archived := true
	if _, err := f.ChannelEdit(thread.ID, &discordgo.ChannelEdit{
		Name:                "INFRA-38 · renamed",
		Archived:            &archived,
		Locked:              &archived,
		AutoArchiveDuration: 1440,
	}); err != nil {
		t.Fatalf("ChannelEdit: %v", err)
	}
	archived = false // the recorded copy must not follow the caller's pointer
	editCalls := f.callsTo("ChannelEdit")
	if len(editCalls) != 1 {
		t.Fatalf("got %d ChannelEdit calls, want 1", len(editCalls))
	}
	edit, ok := editCalls[0].Args["data"].(discordgo.ChannelEdit)
	if !ok {
		t.Fatalf("recorded data has type %T", editCalls[0].Args["data"])
	}
	if edit.Name != "INFRA-38 · renamed" || edit.Archived == nil || !*edit.Archived || edit.Locked == nil || !*edit.Locked || edit.AutoArchiveDuration != 1440 {
		t.Fatalf("unexpected recorded edit: %+v", edit)
	}

	msg, err := f.WebhookThreadExecute("wh-1", "tok", true, thread.ID, &discordgo.WebhookParams{Content: "hi"})
	if err != nil {
		t.Fatalf("WebhookThreadExecute: %v", err)
	}
	if msg.ID == "" || msg.ChannelID != thread.ID {
		t.Fatalf("unexpected fake message: %+v", msg)
	}
	whCalls := f.callsTo("WebhookThreadExecute")
	if len(whCalls) != 1 || whCalls[0].Args["threadID"] != thread.ID {
		t.Fatalf("unexpected WebhookThreadExecute calls: %+v", whCalls)
	}

	if f.callCount("ChannelEdit") != 1 {
		t.Fatalf("callCount(ChannelEdit) = %d, want 1", f.callCount("ChannelEdit"))
	}
	if got := len(f.allCalls()); got != 3 {
		t.Fatalf("allCalls = %d, want 3", got)
	}

	f.reactionAddFunc = func(channelID, messageID, emojiID string) error {
		return nil
	}
	if err := f.MessageReactionAdd(thread.ID, msg.ID, "👀"); err != nil {
		t.Fatalf("MessageReactionAdd: %v", err)
	}
	if got := f.callsTo("MessageReactionAdd")[0].Args["emojiID"]; got != "👀" {
		t.Fatalf("recorded emojiID = %v", got)
	}
}
