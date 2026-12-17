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
	mu       sync.Mutex
	seq      int
	projects map[string]model.Project
	tickets  map[string]model.Ticket
	epics    map[string]model.Epic
	bindings map[string]model.ChannelBinding
	messages []model.ChannelMessage
	runs     []model.AgentRun
	prins    map[string]model.Principal
	steering []model.SteeringMessage
	runsHook func()
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		projects: map[string]model.Project{},
		tickets:  map[string]model.Ticket{},
		epics:    map[string]model.Epic{},
		bindings: map[string]model.ChannelBinding{},
		prins:    map[string]model.Principal{},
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
	return t, nil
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

func (s *fakeStore) GetActiveBinding(_ context.Context, ownerType model.ChannelOwnerType, ownerID string) (model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findBinding(func(b model.ChannelBinding) bool {
		return b.OwnerType == ownerType && b.OwnerID == ownerID && b.State == "active"
	})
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

func (s *fakeStore) MarkBindingArchived(_ context.Context, bindingID, categoryID, slug string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bindings[bindingID]
	if !ok {
		return store.ErrNotFound
	}
	b.State = "archived"
	b.Managed = false
	b.DiscordCategoryID = categoryID
	b.Slug = slug
	now := time.Now()
	b.ArchivedAt = &now
	s.bindings[bindingID] = b
	return nil
}

func (s *fakeStore) MarkBindingDetachedByChannelID(_ context.Context, channelID, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, b := range s.bindings {
		if b.DiscordChannelID == channelID {
			b.State = state
			b.Managed = false
			now := time.Now()
			b.ArchivedAt = &now
			s.bindings[id] = b
		}
	}
	return nil
}

func (s *fakeStore) ListArchivedBindings(_ context.Context, categoryID string) ([]model.ChannelBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.ChannelBinding
	for _, b := range s.bindings {
		if b.State == "archived" && b.DiscordCategoryID == categoryID {
			out = append(out, b)
		}
	}
	return out, nil
}

func (s *fakeStore) AppendMessage(_ context.Context, m model.ChannelMessage) (model.ChannelMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(m.Attachments) == 0 {
		m.Attachments = []byte(`[]`)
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
