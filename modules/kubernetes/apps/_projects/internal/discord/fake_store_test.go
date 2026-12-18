// In-memory botStore for the fake-API Discord tests (no database).

package discord

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

type fakeStore struct {
	mu             sync.Mutex
	seq            int
	projects       map[string]model.Project
	tickets        map[string]model.Ticket
	epics          map[string]model.Epic
	bindings       map[string]model.ChannelBinding
	messages       []model.ChannelMessage
	runs           []model.AgentRun
	prins          map[string]model.Principal
	steering       []model.SteeringMessage
	clarifications map[string]model.Clarification
	completedClars []string
	runsHook       func()

	ticketsHook  func(string)
	projectsHook func(string)
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		projects:       map[string]model.Project{},
		tickets:        map[string]model.Ticket{},
		epics:          map[string]model.Epic{},
		bindings:       map[string]model.ChannelBinding{},
		prins:          map[string]model.Principal{},
		clarifications: map[string]model.Clarification{},
	}
}

func (s *fakeStore) nextID(prefix string) string {
	s.seq++
	return fmt.Sprintf("fake-%s-%d", prefix, s.seq)
}

func (s *fakeStore) SetRunsChangedHook(fn func()) {
	s.mu.Lock()
	s.runsHook = fn
	s.mu.Unlock()
}

func (s *fakeStore) SetTicketsChangedHook(fn func(string)) {
	s.mu.Lock()
	s.ticketsHook = fn
	s.mu.Unlock()
}

func (s *fakeStore) SetProjectsChangedHook(fn func(string)) {
	s.mu.Lock()
	s.projectsHook = fn
	s.mu.Unlock()
}

// putTicket stores t (as create, transition or update would) and fires the
// tickets-changed hook after the "commit".
func (s *fakeStore) putTicket(t model.Ticket) {
	s.mu.Lock()
	s.tickets[t.ID] = t
	hook := s.ticketsHook
	s.mu.Unlock()
	if hook != nil {
		hook(t.ID)
	}
}

func (s *fakeStore) ListTickets(_ context.Context, projectSlug, status, _, _ string, includeClosed bool) ([]model.Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Ticket
	for _, t := range s.tickets {
		p := s.projects[t.ProjectID]
		t.ProjectSlug = p.Slug
		if projectSlug != "" && p.Slug != projectSlug {
			continue
		}
		if status != "" && string(t.Status) != status {
			continue
		}
		if status == "" && !includeClosed && (t.Status == model.StatusDone || t.Status == model.StatusWontFix) {
			continue
		}
		for _, b := range s.bindings {
			if b.OwnerType == model.OwnerTicket && b.OwnerID == t.ID && b.State == "active" && b.Kind == model.ChannelKindThread {
				t.DiscordThreadID = b.DiscordChannelID
			}
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (s *fakeStore) ListLegacyBindings(_ context.Context) ([]model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.ChannelBinding
	for _, b := range s.bindings {
		if b.State == "legacy" {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *fakeStore) ListRunsFiltered(_ context.Context, f store.RunFilter) ([]model.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.AgentRun
	for _, r := range s.runs {
		if f.ActiveOnly && !r.Status.IsActive() {
			continue
		}
		if f.TicketKey != "" && r.TicketKey != f.TicketKey {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *fakeStore) ListProjects(_ context.Context, includeArchived bool) ([]model.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Project
	for _, p := range s.projects {
		if !includeArchived && p.ArchivedAt != nil {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, nil
}

func (s *fakeStore) GetProjectByID(_ context.Context, id string) (model.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	if !ok {
		return model.Project{}, store.ErrNotFound
	}
	return p, nil
}

func (s *fakeStore) GetTicketByKey(_ context.Context, key string) (model.Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.tickets {
		if strings.EqualFold(t.Key, key) {
			if p, ok := s.projects[t.ProjectID]; ok {
				t.ProjectSlug = p.Slug
			}
			s.decorateTicketThread(&t)
			s.tickets[id] = t
			return t, nil
		}
	}
	return model.Ticket{}, store.ErrNotFound
}

func (s *fakeStore) GetTicketByID(_ context.Context, id string) (model.Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tickets[id]
	if !ok {
		return model.Ticket{}, store.ErrNotFound
	}
	if p, ok := s.projects[t.ProjectID]; ok {
		t.ProjectSlug = p.Slug
	}
	s.decorateTicketThread(&t)
	return t, nil
}

func (s *fakeStore) decorateTicketThread(t *model.Ticket) {
	for _, b := range s.bindings {
		if b.OwnerType == model.OwnerTicket && b.OwnerID == t.ID && b.State == "active" && b.Kind == model.ChannelKindThread {
			t.DiscordThreadID = b.DiscordChannelID
			t.DiscordURL = model.DiscordChannelURL(b.DiscordGuildID, b.DiscordChannelID)
			return
		}
	}
}

func (s *fakeStore) GetEpic(_ context.Context, id string) (model.Epic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.epics[id]
	if !ok {
		return model.Epic{}, store.ErrNotFound
	}
	return ep, nil
}

func (s *fakeStore) findBinding(ok func(model.ChannelBinding) bool) (model.ChannelBinding, error) {
	for _, b := range s.bindings {
		if ok(b) {
			return b, nil
		}
	}
	return model.ChannelBinding{}, store.ErrNotFound
}

func (s *fakeStore) GetBoardChannel(_ context.Context, projectID string) (model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findBinding(func(b model.ChannelBinding) bool {
		return b.OwnerType == model.OwnerProject && b.OwnerID == projectID && b.State == "active" && b.Kind == model.ChannelKindChannel
	})
}

func (s *fakeStore) GetTicketThread(_ context.Context, ticketID string) (model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findBinding(func(b model.ChannelBinding) bool {
		return b.OwnerType == model.OwnerTicket && b.OwnerID == ticketID && b.State == "active" && b.Kind == model.ChannelKindThread
	})
}

func (s *fakeStore) ListActiveTicketThreadsByKeys(_ context.Context, keys []string) (map[string]model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wanted := make(map[string]bool, len(keys))
	for _, k := range keys {
		if k = strings.ToUpper(strings.TrimSpace(k)); k != "" {
			wanted[k] = true
		}
	}
	out := make(map[string]model.ChannelBinding)
	if len(wanted) == 0 {
		return out, nil
	}
	for _, b := range s.bindings {
		if b.OwnerType != model.OwnerTicket || b.State != "active" || b.Kind != model.ChannelKindThread {
			continue
		}
		key := b.Slug
		if t, ok := s.tickets[b.OwnerID]; ok && t.Key != "" {
			key = t.Key
		}
		key = strings.ToUpper(strings.TrimSpace(key))
		if wanted[key] {
			out[key] = b
		}
	}
	return out, nil
}

func (s *fakeStore) SetChannelBindingMetaMessageID(_ context.Context, bindingID, metaMessageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if metaMessageID == "" {
		return nil
	}
	if b, ok := s.bindings[bindingID]; ok && b.MetaMessageID == "" {
		b.MetaMessageID = metaMessageID
		s.bindings[bindingID] = b
	}
	return nil
}

func (s *fakeStore) GetBindingByChannelID(_ context.Context, channelID string) (model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findBinding(func(b model.ChannelBinding) bool { return b.DiscordChannelID == channelID })
}

func (s *fakeStore) CreateChannelBinding(_ context.Context, b model.ChannelBinding) (model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b.ID == "" {
		b.ID = s.nextID("binding")
	}
	if b.Kind == "" {
		b.Kind = model.ChannelKindChannel
	}
	b.State = "active"
	b.Managed = true
	b.CreatedAt = time.Now()
	s.bindings[b.ID] = b
	return b, nil
}

func (s *fakeStore) MarkBindingDetachedByChannelID(_ context.Context, channelID, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, b := range s.bindings {
		if b.State != "active" {
			continue
		}
		if b.DiscordChannelID == channelID || (b.Kind == model.ChannelKindThread && b.ParentChannelID == channelID) {
			b.State = state
			b.Managed = false
			now := time.Now()
			b.ArchivedAt = &now
			s.bindings[id] = b
		}
	}
	return nil
}

func (s *fakeStore) AppendMessage(_ context.Context, m model.ChannelMessage) (model.ChannelMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(m.Attachments) == 0 {
		m.Attachments = []byte(`[]`)
	}
	if m.DiscordMessageID != nil && *m.DiscordMessageID != "" {
		for i := range s.messages {
			if s.messages[i].DiscordMessageID != nil && *s.messages[i].DiscordMessageID == *m.DiscordMessageID {
				s.messages[i].Content = m.Content
				return s.messages[i], nil
			}
		}
	}
	if m.ID == "" {
		m.ID = s.nextID("message")
	}
	m.CreatedAt = time.Now()
	s.messages = append(s.messages, m)
	return m, nil
}

func (s *fakeStore) UpdateMessageByDiscordID(_ context.Context, discordMsgID, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.messages {
		if s.messages[i].DiscordMessageID != nil && *s.messages[i].DiscordMessageID == discordMsgID {
			s.messages[i].Content = content
			now := time.Now()
			s.messages[i].EditedAt = &now
		}
	}
	return nil
}

func (s *fakeStore) SoftDeleteMessageByDiscordID(_ context.Context, discordMsgID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.messages {
		if s.messages[i].DiscordMessageID != nil && *s.messages[i].DiscordMessageID == discordMsgID {
			now := time.Now()
			s.messages[i].DeletedAt = &now
		}
	}
	return nil
}

func (s *fakeStore) GetPrincipalByDiscordID(_ context.Context, discordID string) (model.Principal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.prins {
		if p.DiscordActorID == discordID {
			return p, nil
		}
	}
	return model.Principal{}, store.ErrNotFound
}

func (s *fakeStore) ListActiveRunsForTicket(_ context.Context, ticketID string) ([]model.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.AgentRun
	for _, r := range s.runs {
		if r.Status.IsActive() && r.TicketID != nil && *r.TicketID == ticketID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *fakeStore) ListActiveRunsForProject(_ context.Context, projectID string, noTicket bool) ([]model.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.AgentRun
	for _, r := range s.runs {
		if !r.Status.IsActive() || r.ProjectID != projectID {
			continue
		}
		if noTicket && r.TicketID != nil {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *fakeStore) EnqueueSteering(_ context.Context, runID, sender string, mode model.SteeringMode, msg string) (model.SteeringMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := model.SteeringMessage{ID: s.nextID("steer"), RunID: runID, SenderDiscordID: sender, Mode: mode, Message: msg, Status: "pending", CreatedAt: time.Now()}
	s.steering = append(s.steering, m)
	return m, nil
}

func (s *fakeStore) UpdateRunStatus(_ context.Context, runID string, status model.RunStatus, _, _ string, _ int, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.runs {
		if s.runs[i].ID == runID {
			s.runs[i].Status = status
		}
	}
	return nil
}

func (s *fakeStore) CreateRun(_ context.Context, r model.AgentRun) (model.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.ID == "" {
		r.ID = s.nextID("run")
	}
	r.CreatedAt = time.Now()
	s.runs = append(s.runs, r)
	if s.runsHook != nil {
		s.runsHook()
	}
	return r, nil
}

func (s *fakeStore) GetClarification(_ context.Context, id string) (model.Clarification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clarifications[id]
	if !ok {
		return model.Clarification{}, store.ErrNotFound
	}
	return c, nil
}

func (s *fakeStore) CompleteClarificationAnswer(_ context.Context, p store.CompleteClarificationParams) (model.Clarification, model.ChannelMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clarifications[p.ClarificationID]
	if !ok {
		return model.Clarification{}, model.ChannelMessage{}, store.ErrNotFound
	}
	if c.Status != model.ClarificationOpen {
		return c, model.ChannelMessage{}, store.ErrConflict
	}
	answers, err := model.NormalizeClarificationAnswers(c.Questions, p.Answers)
	if err != nil {
		return c, model.ChannelMessage{}, err
	}
	answerMD := model.FormatClarificationAnswer(c.TicketKey, answers)
	var msg model.ChannelMessage
	if p.AnswerMessageID != "" {
		for _, m := range s.messages {
			if m.ID == p.AnswerMessageID {
				msg = m
				break
			}
		}
		if msg.ID == "" {
			return model.Clarification{}, model.ChannelMessage{}, store.ErrNotFound
		}
	} else {
		if p.Source == "" {
			p.Source = "web"
		}
		msg = model.ChannelMessage{
			ID:            s.nextID("message"),
			OwnerType:     model.OwnerTicket,
			OwnerID:       c.TicketID,
			Source:        p.Source,
			AssumedRole:   p.AssumedRole,
			AuthorDisplay: p.AuthorDisplay,
			TrustTier:     p.Trust,
			Content:       answerMD,
			Attachments:   []byte(`[]`),
			CreatedAt:     time.Now(),
		}
		if p.ActorPrincipalID != "" {
			id := p.ActorPrincipalID
			msg.ActorPrincipalID = &id
		}
		s.messages = append(s.messages, msg)
	}
	now := time.Now()
	c.Status = model.ClarificationAnswered
	c.Answers = answers
	c.AnswerMD = answerMD
	c.AnswerMessageID = msg.ID
	c.AnswerSource = p.Source
	c.AnsweredAt = &now
	c.AnsweredBy = p.ActorPrincipalID
	c.AnsweredByDisplay = p.AuthorDisplay
	s.clarifications[c.ID] = c
	s.completedClars = append(s.completedClars, c.ID)
	return c, msg, nil
}
