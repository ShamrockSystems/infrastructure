package discord

// Interactive clarification answering on Discord (INFRA-61): the questions
// message carries an Answer button (ClarificationButtonComponents), clicking
// it opens a modal whose rows are the numbered questions with their options
// in the placeholder, and submitting the modal records the operator's answer
// in the ticket thread and completes the clarification (waking the waiting
// run through the store). Only operator actors may click or submit; a
// non-operator never sees the modal.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/bwmarrin/discordgo"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

const (
	clarificationButtonPrefix = "clarification:answer:"
	clarificationModalPrefix  = "clarification:submit:"
)

// ClarificationButtonComponents is the single Answer button attached to a
// request_clarification message.
func ClarificationButtonComponents(clarificationID string) []discordgo.MessageComponent {
	id := strings.TrimSpace(clarificationID)
	if id == "" {
		return nil
	}
	return []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Answer",
				Style:    discordgo.PrimaryButton,
				CustomID: clarificationButtonPrefix + id,
			},
		}},
	}
}

// ClarificationModalResponse builds the modal shown when the operator clicks
// the Answer button: one short text input per question (Discord allows at
// most five modal rows, matching MaxClarificationQuestions), labelled with
// the question and with its options listed in the placeholder.
func ClarificationModalResponse(clarificationID, ticketKey string, questions []model.ClarificationQuestion) *discordgo.InteractionResponse {
	rows := make([]discordgo.MessageComponent, 0, len(questions))
	for i, q := range questions {
		placeholder := "Type your answer"
		if len(q.Options) > 0 {
			placeholder = "Options: " + strings.Join(q.Options, " | ")
		}
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.TextInput{
				CustomID:    fmt.Sprintf("q%d", i),
				Label:       clipRunes(strings.TrimSpace(q.Question), 45),
				Style:       discordgo.TextInputShort,
				Placeholder: clipRunes(placeholder, 100),
				Required:    true,
				MaxLength:   1000,
			},
		}})
	}
	title := clipRunes("Answer "+strings.TrimSpace(ticketKey), 45)
	if title == "Answer" || title == "Answer " {
		title = "Answer questions"
	}
	return &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID:   clarificationModalPrefix + clarificationID,
			Title:      title,
			Components: rows,
		},
	}
}

// ParseClarificationModalSubmit extracts q0..qN text inputs from a modal
// submission into answers aligned with questions.
func ParseClarificationModalSubmit(questions []model.ClarificationQuestion, data discordgo.ModalSubmitInteractionData) []model.ClarificationAnswer {
	values := map[string]string{}
	for _, comp := range data.Components {
		var rowComps []discordgo.MessageComponent
		switch row := comp.(type) {
		case *discordgo.ActionsRow:
			if row != nil {
				rowComps = row.Components
			}
		case discordgo.ActionsRow:
			rowComps = row.Components
		}
		captureTextInputs(rowComps, values)
	}
	out := make([]model.ClarificationAnswer, 0, len(questions))
	for i, q := range questions {
		out = append(out, model.ClarificationAnswer{
			QuestionID: q.ID,
			Answer:     values[fmt.Sprintf("q%d", i)],
		})
	}
	return out
}

func captureTextInputs(components []discordgo.MessageComponent, values map[string]string) {
	for _, comp := range components {
		switch in := comp.(type) {
		case *discordgo.TextInput:
			if in != nil {
				values[in.CustomID] = in.Value
			}
		case discordgo.TextInput:
			values[in.CustomID] = in.Value
		case *discordgo.ActionsRow:
			if in != nil {
				captureTextInputs(in.Components, values)
			}
		case discordgo.ActionsRow:
			captureTextInputs(in.Components, values)
		}
	}
}

func (b *Bot) clarificationOperatorIdentity(ctx context.Context, i *discordgo.InteractionCreate, uid string) (string, string) {
	display := ""
	if i.Member != nil && i.Member.User != nil {
		display = i.Member.User.Username
	}
	if i.User != nil && display == "" {
		display = i.User.Username
	}
	actorID := ""
	if p, err := b.store.GetPrincipalByDiscordID(ctx, uid); err == nil {
		actorID = p.ID
		if p.DisplayName != "" {
			display = p.DisplayName
		}
	}
	if display == "" {
		display = "Operator"
	}
	return actorID, display
}

func (b *Bot) handleClarificationButton(ctx context.Context, rt interactionTransport, i *discordgo.InteractionCreate, clarificationID string) {
	cl, err := b.store.GetClarification(ctx, clarificationID)
	if errors.Is(err, store.ErrNotFound) {
		respondEphemeral(rt, i, "These questions could not be found.")
		return
	}
	if err != nil {
		respondEphemeral(rt, i, "Could not load the questions: "+err.Error())
		return
	}
	if cl.Status != model.ClarificationOpen {
		respondEphemeral(rt, i, fmt.Sprintf("%s's questions were already %s.", cl.TicketKey, cl.Status))
		return
	}
	if err := rt.InteractionRespond(i.Interaction, ClarificationModalResponse(cl.ID, cl.TicketKey, cl.Questions)); err != nil {
		slog.Warn("discord: failed to open clarification modal", "clarification_id", cl.ID, "err", err)
	}
}

func (b *Bot) handleClarificationModal(ctx context.Context, rt interactionTransport, i *discordgo.InteractionCreate, uid, clarificationID string) {
	cl, err := b.store.GetClarification(ctx, clarificationID)
	if errors.Is(err, store.ErrNotFound) {
		respondEphemeral(rt, i, "These questions could not be found.")
		return
	}
	if err != nil {
		respondEphemeral(rt, i, "Could not load the questions: "+err.Error())
		return
	}
	if cl.Status != model.ClarificationOpen {
		respondEphemeral(rt, i, fmt.Sprintf("%s's questions were already %s.", cl.TicketKey, cl.Status))
		return
	}
	raw := ParseClarificationModalSubmit(cl.Questions, i.ModalSubmitData())
	answers, err := model.NormalizeClarificationAnswers(cl.Questions, raw)
	if err != nil {
		respondEphemeral(rt, i, "Answer every question: "+err.Error())
		return
	}
	content := model.FormatClarificationAnswer(cl.TicketKey, answers)
	actorID, display := b.clarificationOperatorIdentity(ctx, i, uid)
	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	msg, err := b.post(ctx, PostTarget{OwnerType: model.OwnerTicket, OwnerID: cl.TicketID}, actorPtr, "operator", "", display, model.TrustOperator, content, false, nil, nil, "discord")
	if err != nil {
		slog.Warn("discord: failed to post clarification answer", "clarification_id", cl.ID, "err", err)
		respondEphemeral(rt, i, "Could not record the answer: "+err.Error())
		return
	}
	_, _, err = b.store.CompleteClarificationAnswer(ctx, store.CompleteClarificationParams{
		ClarificationID:  cl.ID,
		Answers:          answers,
		ActorPrincipalID: actorID,
		AssumedRole:      "operator",
		AuthorDisplay:    display,
		Trust:            model.TrustOperator,
		Source:           "discord",
		AnswerMessageID:  msg.ID,
	})
	if errors.Is(err, store.ErrConflict) {
		respondEphemeral(rt, i, fmt.Sprintf("%s's questions were already answered.", cl.TicketKey))
		return
	}
	if err != nil {
		slog.Warn("discord: failed to complete clarification", "clarification_id", cl.ID, "err", err)
		respondEphemeral(rt, i, "Could not record the answer: "+err.Error())
		return
	}
	respondEphemeral(rt, i, fmt.Sprintf("Answer recorded for %s; the waiting run wakes with it.", cl.TicketKey))
}
