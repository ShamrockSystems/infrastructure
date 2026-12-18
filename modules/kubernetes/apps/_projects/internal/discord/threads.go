// Pure thread helpers for the board/thread model (INFRA-22): thread names,
// archived/locked state from ticket status, message splitting, and the meta
// message's formatting (INFRA-96-G). They keep no state and make no Discord
// calls, so they are table-tested directly.

package discord

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"shamrock.systems/projects/internal/model"
)

const (
	// maxThreadNameRunes is Discord's hard cap on a channel or thread name.
	maxThreadNameRunes = 100
	// threadNameSeparator is the fixed format between key and title.
	threadNameSeparator = " · "
	// maxMessageParts is how many messages one long post may span before the
	// final part is truncated with an ellipsis.
	maxMessageParts = 4
	// metaAuthor is the display author of the system meta message posted as
	// the first message of every newly created ticket thread.
	metaAuthor = "Shamrock Projects"
	// defaultPublicURL mirrors config.LoadServer's PROJECTS_PUBLIC_URL
	// default so a meta message always carries a Projects URL even when the
	// bot was built with an empty config.
	defaultPublicURL = "https://project.shamrock.systems"
)

// ThreadName builds a Discord thread name from a ticket key and title:
// "KEY · title", at most 100 characters. The key is always kept (unless the
// key alone exceeds Discord's hard cap); the title is collapsed to single
// spaces and truncated with an ellipsis when it does not fit.
func ThreadName(key, title string) string {
	key = strings.TrimSpace(key)
	title = strings.Join(strings.Fields(title), " ")
	if key == "" {
		if title == "" {
			return "thread"
		}
		return clipRunes(title, maxThreadNameRunes)
	}
	if title == "" {
		return clipRunes(key, maxThreadNameRunes)
	}

	budget := maxThreadNameRunes - utf8.RuneCountInString(key) - utf8.RuneCountInString(threadNameSeparator)
	if budget <= 0 {
		return clipRunes(key, maxThreadNameRunes)
	}
	if utf8.RuneCountInString(title) > budget {
		titleRunes := []rune(title)
		if budget == 1 {
			title = "…"
		} else {
			title = strings.TrimSpace(string(titleRunes[:budget-1])) + "…"
		}
	}
	return key + threadNameSeparator + title
}

// ThreadState is the archived/locked pair a ticket's thread should be in.
type ThreadState struct {
	Archived bool
	Locked   bool
}

// ThreadStateFor maps a ticket status to its thread state: done and wontfix
// archive and lock the thread; every other status (including unknown ones)
// leaves it open.
func ThreadStateFor(status model.TicketStatus) ThreadState {
	switch status {
	case model.StatusDone, model.StatusWontFix:
		return ThreadState{Archived: true, Locked: true}
	default:
		return ThreadState{}
	}
}

// SplitMessage splits content into at most maxMessageParts parts of at most
// limit characters (runes) each. It prefers line boundaries; when a cut lands
// inside a fenced code block, the part is closed with the fence marker and
// the next part reopens the same fence and language, so every part renders on
// its own. A single line longer than limit is split at the limit. When the
// content needs more than maxMessageParts parts, the fourth (last) part is
// truncated with an ellipsis (and a closing fence if needed).
func SplitMessage(content string, limit int) []string {
	if limit < 1 {
		limit = 1
	}
	runes := []rune(content)
	if len(runes) <= limit {
		return []string{content}
	}

	parts := make([]string, 0, maxMessageParts)
	pos := 0
	fence := ""
	for pos < len(runes) && len(parts) < maxMessageParts {
		prefix := ""
		if fence != "" {
			prefix = fence + "\n"
		}
		prefixLen := utf8.RuneCountInString(prefix)

		if len(parts) == maxMessageParts-1 {
			parts = append(parts, finalPart(prefix, fence, runes[pos:], limit))
			break
		}

		avail := limit - prefixLen
		if avail < 1 {
			// A limit too small to fit a reopened fence: split without the
			// fence prefix instead of looping.
			prefix = ""
			avail = limit
		}
		if len(runes)-pos <= avail {
			parts = append(parts, prefix+string(runes[pos:]))
			break
		}

		for {
			end := pickSplit(runes, pos, avail)
			chunk := runes[pos:end]
			nextFence := scanFence(fence, chunk)
			part := prefix + string(chunk)
			if nextFence != "" {
				suffix := fenceCloseSuffix(nextFence, part)
				if utf8.RuneCountInString(part)+utf8.RuneCountInString(suffix) > limit {
					if suffixLen := utf8.RuneCountInString(suffix); avail > suffixLen {
						avail -= suffixLen
						continue
					}
					// Degenerate limit: no room for the closing fence.
					nextFence = ""
				} else {
					part += suffix
				}
			}
			parts = append(parts, part)
			fence = nextFence
			pos = end
			break
		}
	}
	return parts
}

// finalPart builds the last allowed part from rest, truncating with an
// ellipsis (and closing an open code fence when there is room) if it does
// not fit.
func finalPart(prefix, fence string, rest []rune, limit int) string {
	prefixLen := utf8.RuneCountInString(prefix)
	avail := limit - prefixLen
	if avail < 1 {
		prefix = ""
		prefixLen = 0
		avail = limit
	}
	if len(rest) <= avail {
		return prefix + string(rest)
	}

	cap := avail - 1 // one rune for the ellipsis
	if cap < 1 {
		cap = 1
	}
	for {
		if cap > len(rest) {
			cap = len(rest)
		}
		take := cap
		for i := take - 1; i >= 0; i-- {
			if rest[i] == '\n' {
				take = i + 1
				break
			}
		}
		body := strings.TrimRight(string(rest[:take]), " \t\r\n")
		suffix := ""
		if endFence := scanFence(fence, []rune(body)); endFence != "" {
			suffix = fenceCloseSuffix(endFence, prefix+body)
		}
		if prefixLen+utf8.RuneCountInString(body)+1+utf8.RuneCountInString(suffix) <= limit {
			return prefix + body + "…" + suffix
		}
		if cap <= 1 {
			return prefix + "…"
		}
		cap -= utf8.RuneCountInString(suffix)
		if cap < 1 {
			cap = 1
		}
	}
}

// pickSplit returns the end index for a chunk starting at pos, at most avail
// runes later, preferring to end just after a newline.
func pickSplit(runes []rune, pos, avail int) int {
	end := pos + avail
	if end > len(runes) {
		end = len(runes)
	}
	for i := end - 1; i >= pos; i-- {
		if runes[i] == '\n' {
			return i + 1
		}
	}
	return end
}

// scanFence walks the lines of chunk and returns the opening fence line if
// the chunk ends inside a fenced code block, or "" if outside. fence is the
// state entering the chunk ("" or the opening fence line).
func scanFence(fence string, chunk []rune) string {
	for _, line := range strings.Split(string(chunk), "\n") {
		if fence == "" {
			if fenceMarker(line) != "" {
				fence = strings.TrimSpace(line)
			}
			continue
		}
		if isFenceClose(line, fenceMarker(fence)) {
			fence = ""
		}
	}
	return fence
}

// fenceMarker returns the leading run of three or more backticks or tildes
// on a line (after optional leading spaces), or "" if the line is not a fence.
func fenceMarker(line string) string {
	t := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(t, "```") && !strings.HasPrefix(t, "~~~") {
		return ""
	}
	ch := t[0]
	i := 0
	for i < len(t) && t[i] == ch {
		i++
	}
	if i < 3 {
		return ""
	}
	return t[:i]
}

// isFenceClose reports whether line closes a fence opened with marker. A
// closing fence uses the same character, at least as many markers, and no
// info string.
func isFenceClose(line, marker string) bool {
	if marker == "" {
		return false
	}
	m := fenceMarker(line)
	if len(m) < len(marker) || !strings.HasPrefix(m, marker[:1]) {
		return false
	}
	rest := strings.TrimLeft(line, " \t")
	rest = strings.TrimPrefix(rest, m)
	return strings.TrimSpace(rest) == ""
}

// fenceCloseSuffix returns what must be appended to part to close fence,
// starting on a new line when part does not already end with one.
func fenceCloseSuffix(fence, part string) string {
	marker := fenceMarker(fence)
	if marker == "" {
		return ""
	}
	if strings.HasSuffix(part, "\n") {
		return marker
	}
	return "\n" + marker
}

// clipRunes shortens s to at most max characters (runes), ending with an
// ellipsis when it had to cut.
func clipRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

// metaRef is a related ticket's key and title for a meta message link.
type metaRef struct {
	key   string
	title string
}

// threadMetaKeys lists the keys of every ticket related to ticket (parent,
// subtasks, blocked-by and blocks), uppercased and deduplicated.
func threadMetaKeys(ticket model.Ticket) []string {
	seen := make(map[string]bool)
	var keys []string
	add := func(key string) {
		key = strings.ToUpper(strings.TrimSpace(key))
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}
	if ticket.Parent != nil {
		add(ticket.Parent.Key)
	} else {
		add(ticket.ParentKey)
	}
	for _, s := range ticket.Subtasks {
		add(s.Key)
	}
	for _, d := range ticket.BlockedBy {
		add(d.Key)
	}
	for _, d := range ticket.Blocks {
		add(d.Key)
	}
	return keys
}

// metaTicketLink renders a markdown link to a ticket's Projects page.
func metaTicketLink(key, title, publicURL string) string {
	key = strings.TrimSpace(key)
	title = strings.Join(strings.Fields(title), " ")
	label := key
	if title != "" {
		label += threadNameSeparator + strings.NewReplacer("[", "\\[", "]", "\\]").Replace(title)
	}
	return "[" + label + "](" + strings.TrimRight(publicURL, "/") + "/t/" + key + ")"
}

// ThreadMeta builds the system meta message posted as the first message of a
// newly created ticket thread (INFRA-96-G): the ticket's Projects link, its
// status/priority line, and compact Projects links for its parent, subtasks,
// blocked-by and blocks. A related ticket also links its Discord thread when
// threadURLs has one (keyed by uppercased ticket key). The message is kept to
// one Discord message (maxPostRunes): long relation lists are trimmed with
// an ellipsis rather than split across messages.
func ThreadMeta(ticket model.Ticket, publicURL string, threadURLs map[string]string) string {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	if base == "" {
		base = defaultPublicURL
	}
	priority := strings.TrimSpace(ticket.Priority)
	if priority == "" {
		priority = "medium"
	}
	header := metaTicketLink(ticket.Key, ticket.Title, base)
	statusLine := fmt.Sprintf("status: %s · priority: %s", ticket.Status, priority)
	lines := []string{header, statusLine}
	used := utf8.RuneCountInString(header) + 1 + utf8.RuneCountInString(statusLine)

	addSection := func(label string, refs []metaRef) {
		entries := make([]string, 0, len(refs))
		for _, r := range refs {
			key := strings.TrimSpace(r.key)
			if key == "" {
				continue
			}
			entry := metaTicketLink(key, r.title, base)
			if u := threadURLs[strings.ToUpper(key)]; u != "" {
				entry += " ([thread](" + u + "))"
			}
			entries = append(entries, entry)
		}
		if len(entries) == 0 {
			return
		}
		prefix := label + ": "
		budget := maxPostRunes - used - 1
		if budget <= utf8.RuneCountInString(prefix) {
			return
		}
		line := prefix + strings.Join(entries, ", ")
		if utf8.RuneCountInString(line) > budget {
			remaining := budget - utf8.RuneCountInString(prefix)
			var kept []string
			for i, entry := range entries {
				sep := ""
				if len(kept) > 0 {
					sep = ", "
				}
				need := utf8.RuneCountInString(sep + entry)
				if i < len(entries)-1 {
					need += utf8.RuneCountInString(", …")
				}
				if need > remaining {
					break
				}
				kept = append(kept, entry)
				remaining -= utf8.RuneCountInString(sep + entry)
			}
			switch {
			case len(kept) == 0:
				line = clipRunes(prefix+entries[0], budget)
			case len(kept) < len(entries):
				line = prefix + strings.Join(kept, ", ") + ", …"
			default:
				line = prefix + strings.Join(kept, ", ")
			}
		}
		if utf8.RuneCountInString(line) > budget {
			line = clipRunes(line, budget)
		}
		lines = append(lines, line)
		used += 1 + utf8.RuneCountInString(line)
	}

	if ticket.Parent != nil {
		addSection("parent", []metaRef{{ticket.Parent.Key, ticket.Parent.Title}})
	} else if ticket.ParentKey != "" {
		addSection("parent", []metaRef{{ticket.ParentKey, ""}})
	}
	subtasks := make([]metaRef, 0, len(ticket.Subtasks))
	for _, s := range ticket.Subtasks {
		subtasks = append(subtasks, metaRef{s.Key, s.Title})
	}
	addSection("subtasks", subtasks)
	blockedBy := make([]metaRef, 0, len(ticket.BlockedBy))
	for _, d := range ticket.BlockedBy {
		blockedBy = append(blockedBy, metaRef{d.Key, d.Title})
	}
	addSection("blocked-by", blockedBy)
	blocks := make([]metaRef, 0, len(ticket.Blocks))
	for _, d := range ticket.Blocks {
		blocks = append(blocks, metaRef{d.Key, d.Title})
	}
	addSection("blocks", blocks)

	content := strings.Join(lines, "\n")
	if utf8.RuneCountInString(content) > maxPostRunes {
		content = clipRunes(content, maxPostRunes)
	}
	return content
}
