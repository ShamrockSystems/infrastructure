// Package discord is the Projects bot's Discord side: the gateway handlers and
// slash commands in bot.go, the discordAPI transport interface, and the pure
// thread helpers of the board/thread model.
//
// The bot talks to Discord through discordAPI for channels, threads,
// webhooks, messages and reactions, so thread and routing behaviour can be
// exercised with a recording fake and no gateway connection (INFRA-22).
// Gateway events, interaction responses, presence and slash-command
// registration stay on *discordgo.Session: they are not part of the
// board/thread model.
//
// discordgo v0.29.0 has every method here. Threads are bare (the operator's
// choice: no starter card), so a thread is opened with ThreadStart directly
// in the board channel; a newly created thread then posts its system meta
// message as the first message (INFRA-96-G). Posts into a thread use
// WebhookThreadExecute so the per-session webhook avatars stay. Thread edits
// (archived, locked, name and auto-archive) go through ChannelEdit's
// Archived, Locked, Name and AutoArchiveDuration fields.
package discord

import "github.com/bwmarrin/discordgo"

// discordAPI is the subset of Discord's REST API the bot uses for channels,
// threads, webhooks, messages and reactions. *discordgo.Session implements
// it; tests use fakeDiscordAPI.
type discordAPI interface {
	// Board and legacy channel management.
	GuildChannelCreateComplex(guildID string, data discordgo.GuildChannelCreateData, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	// ChannelEdit also edits threads: Archived, Locked, Name and
	// AutoArchiveDuration.
	ChannelEdit(channelID string, data *discordgo.ChannelEdit, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	// Channel reads a channel or thread, including a thread's archived and
	// locked state, so the lifecycle reconcile sees Discord's real state.
	Channel(channelID string, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	// ChannelPermissionSet makes an archived project's board read-only.
	ChannelPermissionSet(channelID, targetID string, targetType discordgo.PermissionOverwriteType, allow, deny int64, options ...discordgo.RequestOption) error

	// Threads. ThreadStart starts a bare public thread in the channel,
	// without a starter message.
	ThreadStart(channelID, name string, typ discordgo.ChannelType, archiveDuration int, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	ThreadJoin(id string, options ...discordgo.RequestOption) error

	// Webhook posts. WebhookThreadExecute posts into a thread under the
	// board channel's webhook.
	WebhookExecute(webhookID, token string, wait bool, data *discordgo.WebhookParams, options ...discordgo.RequestOption) (*discordgo.Message, error)
	WebhookThreadExecute(webhookID, token string, wait bool, threadID string, data *discordgo.WebhookParams, options ...discordgo.RequestOption) (*discordgo.Message, error)

	// Direct messages and reactions.
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageEditComplex(m *discordgo.MessageEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	MessageReactionAdd(channelID, messageID, emojiID string, options ...discordgo.RequestOption) error

	// Webhook discovery and creation.
	ChannelWebhooks(channelID string, options ...discordgo.RequestOption) ([]*discordgo.Webhook, error)
	WebhookCreate(channelID, name, avatar string, options ...discordgo.RequestOption) (*discordgo.Webhook, error)
}

var _ discordAPI = (*discordgo.Session)(nil)
