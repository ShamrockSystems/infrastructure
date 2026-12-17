// Recording fake of discordAPI for tests.

package discord

import (
	"fmt"
	"net/http"
	"sync"

	"github.com/bwmarrin/discordgo"
)

// fakeDiscordAPI is a recording discordAPI for tests: every call is captured
// with a copy of its arguments, methods return predictable fake IDs unless a
// per-method hook overrides the result or the error. It has no network or
// gateway dependencies.
//
// It also simulates the channels it created: a thread's name, archived and
// locked state follow ChannelEdit, Channel returns the current state, and a
// channel passed to deleteChannel answers every later call with Discord's
// 404 Unknown Channel.
type fakeDiscordAPI struct {
	mu    sync.Mutex
	calls []fakeCall
	seq   int

	channels map[string]*discordgo.Channel
	deleted  map[string]bool

	guildChannelCreateFunc   func(guildID string, data discordgo.GuildChannelCreateData) (*discordgo.Channel, error)
	channelEditFunc          func(channelID string, data *discordgo.ChannelEdit) (*discordgo.Channel, error)
	threadStartFunc          func(channelID, name string, typ discordgo.ChannelType, archiveDuration int) (*discordgo.Channel, error)
	threadJoinFunc           func(id string) error
	webhookExecuteFunc       func(webhookID, token string, wait bool, data *discordgo.WebhookParams) (*discordgo.Message, error)
	webhookThreadExecuteFunc func(webhookID, token string, wait bool, threadID string, data *discordgo.WebhookParams) (*discordgo.Message, error)
	messageSendFunc          func(channelID string, data *discordgo.MessageSend) (*discordgo.Message, error)
	messageEditFunc          func(m *discordgo.MessageEdit) (*discordgo.Message, error)
	reactionAddFunc          func(channelID, messageID, emojiID string) error
	channelWebhooksFunc      func(channelID string) ([]*discordgo.Webhook, error)
	webhookCreateFunc        func(channelID, name, avatar string) (*discordgo.Webhook, error)
	permissionSetFunc        func(channelID, targetID string, targetType discordgo.PermissionOverwriteType, allow, deny int64) error
}

// errUnknownChannel is the error discordgo returns for a deleted channel.
func errUnknownChannel() error {
	return &discordgo.RESTError{
		Response: &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found"},
		Message:  &discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownChannel, Message: "Unknown Channel"},
	}
}

// track stores ch as a live simulated channel.
func (f *fakeDiscordAPI) track(ch *discordgo.Channel) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.channels == nil {
		f.channels = map[string]*discordgo.Channel{}
	}
	c := *ch
	if ch.ThreadMetadata != nil {
		md := *ch.ThreadMetadata
		c.ThreadMetadata = &md
	}
	f.channels[ch.ID] = &c
}

// isDeleted reports whether id was deleted with deleteChannel.
func (f *fakeDiscordAPI) isDeleted(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleted[id]
}

// deleteChannel simulates deleting a channel or thread in Discord.
func (f *fakeDiscordAPI) deleteChannel(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleted == nil {
		f.deleted = map[string]bool{}
	}
	f.deleted[id] = true
	delete(f.channels, id)
}

// state returns a copy of a simulated channel's current state.
func (f *fakeDiscordAPI) state(id string) (discordgo.Channel, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.channels[id]
	if !ok {
		return discordgo.Channel{}, false
	}
	c := *ch
	if ch.ThreadMetadata != nil {
		md := *ch.ThreadMetadata
		c.ThreadMetadata = &md
	}
	return c, true
}

// setThreadState changes a simulated thread as if someone did it in
// Discord (for example the 7-day auto-archive or a hand rename).
func (f *fakeDiscordAPI) setThreadState(id string, archived, locked bool, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.channels[id]
	if !ok {
		return
	}
	if ch.ThreadMetadata == nil {
		ch.ThreadMetadata = &discordgo.ThreadMetadata{}
	}
	ch.ThreadMetadata.Archived = archived
	ch.ThreadMetadata.Locked = locked
	if name != "" {
		ch.Name = name
	}
}

func (f *fakeDiscordAPI) Channel(channelID string, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	f.record("Channel", map[string]any{"channelID": channelID})
	if f.isDeleted(channelID) {
		return nil, errUnknownChannel()
	}
	if ch, ok := f.state(channelID); ok {
		return &ch, nil
	}
	return &discordgo.Channel{ID: channelID}, nil
}

func (f *fakeDiscordAPI) ChannelPermissionSet(channelID, targetID string, targetType discordgo.PermissionOverwriteType, allow, deny int64, _ ...discordgo.RequestOption) error {
	f.record("ChannelPermissionSet", map[string]any{
		"channelID":  channelID,
		"targetID":   targetID,
		"targetType": targetType,
		"allow":      allow,
		"deny":       deny,
	})
	if f.permissionSetFunc != nil {
		return f.permissionSetFunc(channelID, targetID, targetType, allow, deny)
	}
	if f.isDeleted(channelID) {
		return errUnknownChannel()
	}
	return nil
}

// fakeCall is one recorded transport call. Args are named by the method's
// parameters; struct arguments are recorded as copies.
type fakeCall struct {
	Method string
	Args   map[string]any
}

var _ discordAPI = (*fakeDiscordAPI)(nil)

func (f *fakeDiscordAPI) record(method string, args map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{Method: method, Args: args})
}

func (f *fakeDiscordAPI) nextID(kind string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	return fmt.Sprintf("fake-%s-%d", kind, f.seq)
}

// callsTo returns a copy of every recorded call to method, in order.
func (f *fakeDiscordAPI) callsTo(method string) []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// callCount returns how many times method was called.
func (f *fakeDiscordAPI) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

// allCalls returns a copy of every recorded call, in order.
func (f *fakeDiscordAPI) allCalls() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeDiscordAPI) GuildChannelCreateComplex(guildID string, data discordgo.GuildChannelCreateData, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	f.record("GuildChannelCreateComplex", map[string]any{"guildID": guildID, "data": data})
	if f.guildChannelCreateFunc != nil {
		return f.guildChannelCreateFunc(guildID, data)
	}
	ch := &discordgo.Channel{
		ID:       f.nextID("channel"),
		GuildID:  guildID,
		Name:     data.Name,
		Topic:    data.Topic,
		Type:     data.Type,
		ParentID: data.ParentID,
	}
	f.track(ch)
	return ch, nil
}

func (f *fakeDiscordAPI) ChannelEdit(channelID string, data *discordgo.ChannelEdit, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	f.record("ChannelEdit", map[string]any{"channelID": channelID, "data": cloneChannelEdit(data)})
	if f.channelEditFunc != nil {
		return f.channelEditFunc(channelID, data)
	}
	if f.isDeleted(channelID) {
		return nil, errUnknownChannel()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.channels[channelID]
	if !ok {
		ch = &discordgo.Channel{ID: channelID}
	}
	if data != nil {
		if data.Name != "" {
			ch.Name = data.Name
		}
		if data.Archived != nil || data.Locked != nil {
			if ch.ThreadMetadata == nil {
				ch.ThreadMetadata = &discordgo.ThreadMetadata{}
			}
			if data.Archived != nil {
				ch.ThreadMetadata.Archived = *data.Archived
			}
			if data.Locked != nil {
				ch.ThreadMetadata.Locked = *data.Locked
			}
		}
	}
	out := *ch
	if ch.ThreadMetadata != nil {
		md := *ch.ThreadMetadata
		out.ThreadMetadata = &md
	}
	return &out, nil
}

func (f *fakeDiscordAPI) ThreadStart(channelID, name string, typ discordgo.ChannelType, archiveDuration int, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	f.record("ThreadStart", map[string]any{
		"channelID":       channelID,
		"name":            name,
		"type":            typ,
		"archiveDuration": archiveDuration,
	})
	if f.threadStartFunc != nil {
		return f.threadStartFunc(channelID, name, typ, archiveDuration)
	}
	if f.isDeleted(channelID) {
		return nil, errUnknownChannel()
	}
	ch := &discordgo.Channel{
		ID:       f.nextID("thread"),
		Name:     name,
		Type:     typ,
		ParentID: channelID,
		ThreadMetadata: &discordgo.ThreadMetadata{
			AutoArchiveDuration: archiveDuration,
		},
	}
	f.track(ch)
	return ch, nil
}

func (f *fakeDiscordAPI) ThreadJoin(id string, _ ...discordgo.RequestOption) error {
	f.record("ThreadJoin", map[string]any{"id": id})
	if f.threadJoinFunc != nil {
		return f.threadJoinFunc(id)
	}
	if f.isDeleted(id) {
		return errUnknownChannel()
	}
	return nil
}

func (f *fakeDiscordAPI) WebhookExecute(webhookID, token string, wait bool, data *discordgo.WebhookParams, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	params := discordgo.WebhookParams{}
	if data != nil {
		params = *data
	}
	f.record("WebhookExecute", map[string]any{
		"webhookID": webhookID,
		"token":     token,
		"wait":      wait,
		"data":      params,
	})
	if f.webhookExecuteFunc != nil {
		return f.webhookExecuteFunc(webhookID, token, wait, data)
	}
	return &discordgo.Message{ID: f.nextID("message")}, nil
}

func (f *fakeDiscordAPI) WebhookThreadExecute(webhookID, token string, wait bool, threadID string, data *discordgo.WebhookParams, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	params := discordgo.WebhookParams{}
	if data != nil {
		params = *data
	}
	f.record("WebhookThreadExecute", map[string]any{
		"webhookID": webhookID,
		"token":     token,
		"wait":      wait,
		"threadID":  threadID,
		"data":      params,
	})
	if f.webhookThreadExecuteFunc != nil {
		return f.webhookThreadExecuteFunc(webhookID, token, wait, threadID, data)
	}
	if f.isDeleted(threadID) {
		return nil, errUnknownChannel()
	}
	return &discordgo.Message{ID: f.nextID("message"), ChannelID: threadID}, nil
}

func (f *fakeDiscordAPI) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	send := discordgo.MessageSend{}
	if data != nil {
		send = *data
	}
	f.record("ChannelMessageSendComplex", map[string]any{"channelID": channelID, "data": send})
	if f.messageSendFunc != nil {
		return f.messageSendFunc(channelID, data)
	}
	return &discordgo.Message{ID: f.nextID("message"), ChannelID: channelID}, nil
}

func (f *fakeDiscordAPI) ChannelMessageEditComplex(m *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.record("ChannelMessageEditComplex", map[string]any{"messageEdit": cloneMessageEdit(m)})
	if f.messageEditFunc != nil {
		return f.messageEditFunc(m)
	}
	msg := &discordgo.Message{ID: f.nextID("message")}
	if m != nil {
		msg.ID = m.ID
		msg.ChannelID = m.Channel
	}
	return msg, nil
}

func (f *fakeDiscordAPI) MessageReactionAdd(channelID, messageID, emojiID string, _ ...discordgo.RequestOption) error {
	f.record("MessageReactionAdd", map[string]any{
		"channelID": channelID,
		"messageID": messageID,
		"emojiID":   emojiID,
	})
	if f.reactionAddFunc != nil {
		return f.reactionAddFunc(channelID, messageID, emojiID)
	}
	return nil
}

func (f *fakeDiscordAPI) ChannelWebhooks(channelID string, _ ...discordgo.RequestOption) ([]*discordgo.Webhook, error) {
	f.record("ChannelWebhooks", map[string]any{"channelID": channelID})
	if f.channelWebhooksFunc != nil {
		return f.channelWebhooksFunc(channelID)
	}
	return nil, nil
}

func (f *fakeDiscordAPI) WebhookCreate(channelID, name, avatar string, _ ...discordgo.RequestOption) (*discordgo.Webhook, error) {
	f.record("WebhookCreate", map[string]any{
		"channelID": channelID,
		"name":      name,
		"avatar":    avatar,
	})
	if f.webhookCreateFunc != nil {
		return f.webhookCreateFunc(channelID, name, avatar)
	}
	return &discordgo.Webhook{
		ID:        f.nextID("webhook"),
		ChannelID: channelID,
		Name:      name,
		Token:     "fake-webhook-token",
	}, nil
}

func cloneChannelEdit(data *discordgo.ChannelEdit) discordgo.ChannelEdit {
	if data == nil {
		return discordgo.ChannelEdit{}
	}
	c := *data
	c.NSFW = cloneBoolPtr(c.NSFW)
	c.Position = cloneIntPtr(c.Position)
	c.RateLimitPerUser = cloneIntPtr(c.RateLimitPerUser)
	c.DefaultThreadRateLimitPerUser = cloneIntPtr(c.DefaultThreadRateLimitPerUser)
	c.Archived = cloneBoolPtr(c.Archived)
	c.Locked = cloneBoolPtr(c.Locked)
	c.Invitable = cloneBoolPtr(c.Invitable)
	if c.Flags != nil {
		v := *c.Flags
		c.Flags = &v
	}
	return c
}

func cloneMessageEdit(m *discordgo.MessageEdit) discordgo.MessageEdit {
	if m == nil {
		return discordgo.MessageEdit{}
	}
	c := *m
	c.Content = cloneStrPtr(c.Content)
	if c.Embed != nil {
		v := *c.Embed
		c.Embed = &v
	}
	return c
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
