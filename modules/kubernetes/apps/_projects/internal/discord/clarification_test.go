package discord

import (
	"context"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"shamrock.systems/projects/internal/model"
)

type fakeInteractionTransport struct {
	responses []*discordgo.InteractionResponse
}

func (f *fakeInteractionTransport) InteractionRespond(_ *discordgo.Interaction, resp *discordgo.InteractionResponse, _ ...discordgo.RequestOption) error {
	f.responses = append(f.responses, resp)
	return nil
}

func TestPostClarificationIncludesAnswerButton(t *testing.T) {
	b, f, st, _, ticket := boardFixture()
	ctx := context.Background()
	actor := "actor-1"
	msg, err := b.PostClarification(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: ticket.ID}, &actor, "worker", "run-1", "herdr VM [worker]", model.TrustInternal, "**Questions about INFRA-39**", false, "clar-1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Content != "**Questions about INFRA-39**" {
		t.Fatalf("stored message = %+v", msg)
	}
	execCalls := f.callsTo("WebhookThreadExecute")
	if len(execCalls) < 2 {
		t.Fatalf("WebhookThreadExecute calls = %d, want meta then question", len(execCalls))
	}
	params := execCalls[len(execCalls)-1].Args["data"].(discordgo.WebhookParams)
	if len(params.Components) != 1 {
		t.Fatalf("components = %#v, want one action row", params.Components)
	}
	var row discordgo.ActionsRow
	switch r := params.Components[0].(type) {
	case discordgo.ActionsRow:
		row = r
	case *discordgo.ActionsRow:
		row = *r
	default:
		t.Fatalf("component type = %T, want ActionsRow", params.Components[0])
	}
	if len(row.Components) != 1 {
		t.Fatalf("row components = %#v", row.Components)
	}
	btn, ok := row.Components[0].(discordgo.Button)
	if !ok {
		if p, isPtr := row.Components[0].(*discordgo.Button); isPtr {
			btn, ok = *p, true
		}
	}
	if !ok {
		t.Fatalf("row component type = %T, want Button", row.Components[0])
	}
	if btn.CustomID != clarificationButtonPrefix+"clar-1" || btn.Label != "Answer" || btn.Style != discordgo.PrimaryButton {
		t.Fatalf("button = %+v", btn)
	}
	// The stored message is linked on the ticket like any other.
	if msg.OwnerID != ticket.ID || st.messages[len(st.messages)-1].ID != msg.ID {
		t.Fatalf("message not stored for ticket: %+v", msg)
	}
}

func TestClarificationButtonOpensModalForOperatorOnly(t *testing.T) {
	b, _, st, proj, ticket, _, thread := inboundFixture(t)
	ctx := context.Background()
	st.mu.Lock()
	st.clarifications["clar-1"] = model.Clarification{
		ID: "clar-1", ProjectID: proj.ID, ProjectSlug: proj.Slug,
		TicketID: ticket.ID, TicketKey: ticket.Key, Status: model.ClarificationOpen,
		Questions: []model.ClarificationQuestion{
			{ID: "q1", Question: "Which host?", Options: []string{"greennet", "hellebore0"}},
			{ID: "q2", Question: "Why?"},
		},
	}
	st.mu.Unlock()

	button := func(userID string) *discordgo.InteractionCreate {
		return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
			Type:      discordgo.InteractionMessageComponent,
			ChannelID: thread.DiscordChannelID,
			Member:    &discordgo.Member{User: &discordgo.User{ID: userID, Username: "discord-user"}},
			Data: discordgo.MessageComponentInteractionData{
				CustomID:      clarificationButtonPrefix + "clar-1",
				ComponentType: discordgo.ButtonComponent,
			},
		}}
	}

	// A non-operator is refused without seeing the modal.
	rt := &fakeInteractionTransport{}
	b.handleInteraction(ctx, rt, button("stranger"))
	if len(rt.responses) != 1 || rt.responses[0].Type != discordgo.InteractionResponseChannelMessageWithSource ||
		rt.responses[0].Data.Flags&discordgo.MessageFlagsEphemeral == 0 || !strings.Contains(rt.responses[0].Data.Content, "Permission denied") {
		t.Fatalf("non-operator response = %+v", rt.responses)
	}

	// An operator gets the modal with each question and its options.
	rt = &fakeInteractionTransport{}
	b.handleInteraction(ctx, rt, button("op-user"))
	if len(rt.responses) != 1 {
		t.Fatalf("operator responses = %d, want 1", len(rt.responses))
	}
	resp := rt.responses[0]
	if resp.Type != discordgo.InteractionResponseModal {
		t.Fatalf("response type = %v, want modal (%+v)", resp.Type, resp)
	}
	if resp.Data.CustomID != clarificationModalPrefix+"clar-1" || resp.Data.Title != "Answer INFRA-39" {
		t.Fatalf("modal header = %q %q", resp.Data.CustomID, resp.Data.Title)
	}
	if len(resp.Data.Components) != 2 {
		t.Fatalf("modal rows = %d, want 2", len(resp.Data.Components))
	}
	row, ok := resp.Data.Components[0].(discordgo.ActionsRow)
	if !ok {
		if p, isPtr := resp.Data.Components[0].(*discordgo.ActionsRow); isPtr {
			row, ok = *p, true
		}
	}
	if !ok || len(row.Components) != 1 {
		t.Fatalf("first modal row = %#v", resp.Data.Components[0])
	}
	in, ok := row.Components[0].(discordgo.TextInput)
	if !ok {
		if p, isPtr := row.Components[0].(*discordgo.TextInput); isPtr {
			in, ok = *p, true
		}
	}
	if !ok {
		t.Fatalf("first modal input = %T", row.Components[0])
	}
	if in.CustomID != "q0" || in.Label != "Which host?" || !strings.Contains(in.Placeholder, "greennet | hellebore0") || !in.Required {
		t.Fatalf("first modal input = %+v", in)
	}

	// Once answered, clicking the button again says so without a modal.
	st.mu.Lock()
	c := st.clarifications["clar-1"]
	c.Status = model.ClarificationAnswered
	st.clarifications["clar-1"] = c
	st.mu.Unlock()
	rt = &fakeInteractionTransport{}
	b.handleInteraction(ctx, rt, button("op-user"))
	if len(rt.responses) != 1 || rt.responses[0].Type == discordgo.InteractionResponseModal || !strings.Contains(rt.responses[0].Data.Content, "already answered") {
		t.Fatalf("answered button response = %+v", rt.responses)
	}
}

func TestClarificationModalSubmitRecordsAnswer(t *testing.T) {
	b, f, st, proj, ticket, _, thread := inboundFixture(t)
	ctx := context.Background()
	st.mu.Lock()
	st.clarifications["clar-1"] = model.Clarification{
		ID: "clar-1", ProjectID: proj.ID, ProjectSlug: proj.Slug,
		TicketID: ticket.ID, TicketKey: ticket.Key, Status: model.ClarificationOpen,
		Questions: []model.ClarificationQuestion{
			{ID: "q1", Question: "Which host?", Options: []string{"greennet", "hellebore0"}},
			{ID: "q2", Question: "Why?"},
		},
	}
	st.mu.Unlock()

	submit := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		Type:      discordgo.InteractionModalSubmit,
		ChannelID: thread.DiscordChannelID,
		Member:    &discordgo.Member{User: &discordgo.User{ID: "op-user", Username: "Operator"}},
		Data: discordgo.ModalSubmitInteractionData{
			CustomID: clarificationModalPrefix + "clar-1",
			Components: []discordgo.MessageComponent{
				&discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: "q0", Value: "greennet"}}},
				&discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: "q1", Value: "it routes home"}}},
			},
		},
	}}

	rt := &fakeInteractionTransport{}
	b.handleInteraction(ctx, rt, submit)
	if len(rt.responses) != 1 || rt.responses[0].Type != discordgo.InteractionResponseChannelMessageWithSource ||
		rt.responses[0].Data.Flags&discordgo.MessageFlagsEphemeral == 0 || !strings.Contains(rt.responses[0].Data.Content, "Answer recorded for INFRA-39") {
		t.Fatalf("modal submit response = %+v", rt.responses)
	}

	st.mu.Lock()
	answered := st.clarifications["clar-1"]
	completed := append([]string(nil), st.completedClars...)
	messages := append([]model.ChannelMessage(nil), st.messages...)
	st.mu.Unlock()
	if answered.Status != model.ClarificationAnswered || answered.AnswerSource != "discord" || answered.AnswerMessageID == "" {
		t.Fatalf("clarification after modal = %+v", answered)
	}
	if len(answered.Answers) != 2 || answered.Answers[0].QuestionID != "q1" || answered.Answers[0].Answer != "greennet" || answered.Answers[1].Answer != "it routes home" {
		t.Fatalf("answers = %+v", answered.Answers)
	}
	if len(completed) != 1 || completed[0] != "clar-1" {
		t.Fatalf("completed = %v", completed)
	}
	if len(messages) != 1 {
		t.Fatalf("ticket messages = %+v, want one answer", messages)
	}
	msg := messages[0]
	if msg.OwnerType != model.OwnerTicket || msg.OwnerID != ticket.ID || msg.Source != "discord" ||
		msg.TrustTier != model.TrustOperator || msg.AssumedRole != "operator" {
		t.Fatalf("answer message = %+v", msg)
	}
	for _, want := range []string{"Which host?", "greennet", "Why?", "it routes home"} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("answer message lacks %q:\n%s", want, msg.Content)
		}
	}
	// The answer is also mirrored into the Discord thread.
	execCalls := f.callsTo("WebhookThreadExecute")
	if len(execCalls) == 0 {
		t.Fatal("answer was not posted to the Discord thread")
	}
	params := execCalls[len(execCalls)-1].Args["data"].(discordgo.WebhookParams)
	if !strings.Contains(params.Content, "it routes home") {
		t.Fatalf("posted thread message = %q", params.Content)
	}

	// A second submission for the same clarification is refused and posts nothing.
	before := len(st.messages)
	rt = &fakeInteractionTransport{}
	b.handleInteraction(ctx, rt, submit)
	if len(rt.responses) != 1 || !strings.Contains(rt.responses[0].Data.Content, "already answered") {
		t.Fatalf("second submit response = %+v", rt.responses)
	}
	st.mu.Lock()
	after := len(st.messages)
	st.mu.Unlock()
	if after != before {
		t.Fatalf("second submit posted %d more message(s)", after-before)
	}
}
