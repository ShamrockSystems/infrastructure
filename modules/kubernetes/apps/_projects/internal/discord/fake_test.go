// Recording fake of discordAPI for tests.

package discord

import (
	"fmt"
	"sync"

	"github.com/bwmarrin/discordgo"
)

// fakeDiscordAPI is a recording discordAPI for tests: every call is captured
// with a copy of its arguments, methods return predictable fake IDs unless a
// per-method hook overrides the result or the error. It has no network or
// gateway dependencies.
type fakeDiscordAPI struct {
	mu    sync.Mutex
	calls []fakeCall
	seq   int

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
	return &discordgo.Channel{
		ID:       f.nextID("channel"),
		GuildID:  guildID,
		Name:     data.Name,
		Topic:    data.Topic,
		Type:     data.Type,
		ParentID: data.ParentID,
	}, nil
}

func (f *fakeDiscordAPI) ChannelEdit(channelID string, data *discordgo.ChannelEdit, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	f.record("ChannelEdit", map[string]any{"channelID": channelID, "data": cloneChannelEdit(data)})
	if f.channelEditFunc != nil {
		return f.channelEditFunc(channelID, data)
	}
	ch := &discordgo.Channel{ID: channelID}
	if data != nil {
		ch.Name = data.Name
		if data.Archived != nil {
			ch.ThreadMetadata = &discordgo.ThreadMetadata{Archived: *data.Archived}
		}
	}
	return ch, nil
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
	return &discordgo.Channel{
		ID:       f.nextID("thread"),
		Name:     name,
		Type:     typ,
		ParentID: channelID,
		ThreadMetadata: &discordgo.ThreadMetadata{
			AutoArchiveDuration: archiveDuration,
		},
	}, nil
}

func (f *fakeDiscordAPI) ThreadJoin(id string, _ ...discordgo.RequestOption) error {
	f.record("ThreadJoin", map[string]any{"id": id})
	if f.threadJoinFunc != nil {
		return f.threadJoinFunc(id)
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
