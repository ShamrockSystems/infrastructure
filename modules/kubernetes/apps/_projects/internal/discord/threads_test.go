package discord

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"shamrock.systems/projects/internal/model"
)

func TestThreadName(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		title string
		want  string
	}{
		{
			name:  "simple",
			key:   "INFRA-22",
			title: "Rework Discord",
			want:  "INFRA-22 · Rework Discord",
		},
		{
			name:  "whitespace collapsed",
			key:   "INFRA-22",
			title: "  Rework\n Discord\t threads  ",
			want:  "INFRA-22 · Rework Discord threads",
		},
		{
			name:  "key is trimmed",
			key:   "  INFRA-22 ",
			title: "Rework Discord",
			want:  "INFRA-22 · Rework Discord",
		},
		{
			name:  "empty title keeps just the key",
			key:   "INFRA-22",
			title: "   ",
			want:  "INFRA-22",
		},
		{
			name:  "empty key falls back to the title",
			key:   "",
			title: "Rework Discord",
			want:  "Rework Discord",
		},
		{
			name:  "both empty",
			key:   "",
			title: "",
			want:  "thread",
		},
		{
			name:  "title fills exactly the budget",
			key:   "INFRA-22",
			title: strings.Repeat("a", 100-utf8.RuneCountInString("INFRA-22")-utf8.RuneCountInString(" · ")),
			want:  "INFRA-22 · " + strings.Repeat("a", 100-utf8.RuneCountInString("INFRA-22")-utf8.RuneCountInString(" · ")),
		},
		{
			name:  "one rune over the budget is truncated with an ellipsis",
			key:   "INFRA-22",
			title: strings.Repeat("a", 100-utf8.RuneCountInString("INFRA-22")-utf8.RuneCountInString(" · ")+1),
			want:  "INFRA-22 · " + strings.Repeat("a", 100-utf8.RuneCountInString("INFRA-22")-utf8.RuneCountInString(" · ")-1) + "…",
		},
		{
			name:  "long title keeps the key",
			key:   "INFRA-22",
			title: strings.Repeat("x", 200),
			want:  "INFRA-22 · " + strings.Repeat("x", 100-utf8.RuneCountInString("INFRA-22")-utf8.RuneCountInString(" · ")-1) + "…",
		},
		{
			name:  "multibyte title is cut by runes",
			key:   "INFRA-22",
			title: strings.Repeat("🎉", 150),
			want:  "INFRA-22 · " + strings.Repeat("🎉", 100-utf8.RuneCountInString("INFRA-22")-utf8.RuneCountInString(" · ")-1) + "…",
		},
		{
			name:  "long key is kept and leaves a short title",
			key:   strings.Repeat("K", 90),
			title: "Title",
			want:  strings.Repeat("K", 90) + " · Title",
		},
		{
			name:  "key with no room for a title stays alone",
			key:   strings.Repeat("K", 97),
			title: "Title",
			want:  strings.Repeat("K", 97),
		},
		{
			name:  "key over the hard cap is clipped to 100",
			key:   strings.Repeat("K", 120),
			title: "Title",
			want:  strings.Repeat("K", 99) + "…",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ThreadName(tc.key, tc.title)
			if got != tc.want {
				t.Fatalf("ThreadName(%q, %q) = %q, want %q", tc.key, tc.title, got, tc.want)
			}
			if n := utf8.RuneCountInString(got); n > maxThreadNameRunes {
				t.Fatalf("ThreadName(%q, %q) is %d runes, want at most %d", tc.key, tc.title, n, maxThreadNameRunes)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("ThreadName(%q, %q) is not valid UTF-8: %q", tc.key, tc.title, got)
			}
			trimmedKey := strings.TrimSpace(tc.key)
			if trimmedKey != "" && utf8.RuneCountInString(trimmedKey) <= 90 && !strings.HasPrefix(got, trimmedKey) {
				t.Fatalf("ThreadName(%q, %q) = %q does not start with the key", tc.key, tc.title, got)
			}
		})
	}
}

func TestThreadStateFor(t *testing.T) {
	cases := []struct {
		name   string
		status model.TicketStatus
		want   ThreadState
	}{
		{"done archives and locks", model.StatusDone, ThreadState{Archived: true, Locked: true}},
		{"wontfix archives and locks", model.StatusWontFix, ThreadState{Archived: true, Locked: true}},
		{"triage is open", model.StatusTriage, ThreadState{}},
		{"backlog is open", model.StatusBacklog, ThreadState{}},
		{"ready is open", model.StatusReady, ThreadState{}},
		{"in progress is open", model.StatusInProgress, ThreadState{}},
		{"in review is open", model.StatusInReview, ThreadState{}},
		{"blocked is open", model.StatusBlocked, ThreadState{}},
		{"empty status is open", model.TicketStatus(""), ThreadState{}},
		{"unknown status is open", model.TicketStatus("archived"), ThreadState{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ThreadStateFor(tc.status); got != tc.want {
				t.Fatalf("ThreadStateFor(%q) = %+v, want %+v", tc.status, got, tc.want)
			}
		})
	}

	for _, status := range model.AllStatuses {
		wantClosed := status == model.StatusDone || status == model.StatusWontFix
		got := ThreadStateFor(status)
		if got.Archived != wantClosed || got.Locked != wantClosed {
			t.Fatalf("ThreadStateFor(%q) = %+v, want archived=%v locked=%v", status, got, wantClosed, wantClosed)
		}
	}
}

func TestSplitMessage(t *testing.T) {
	fenceContent := "```go\nline1\nline2\nline3\n```"
	tildesContent := "~~~\nline1\nline2\nline3\n~~~"
	longLine := strings.Repeat("a", 25)
	multiLine := strings.Repeat("line\n", 20)
	exactFourParts := strings.Repeat("line\n", 8)
	fencedLong := "```go\n" + strings.Repeat("line\n", 30) + "```"
	multibyte := strings.Repeat("é", 25)

	cases := []struct {
		name    string
		content string
		limit   int
		want    []string
		check   func(t *testing.T, parts []string)
	}{
		{
			name:    "short content is one part",
			content: "hello",
			limit:   10,
			want:    []string{"hello"},
		},
		{
			name:    "empty content is one empty part",
			content: "",
			limit:   10,
			want:    []string{""},
		},
		{
			name:    "content exactly at the limit is untouched",
			content: "abcdefghij",
			limit:   10,
			want:    []string{"abcdefghij"},
		},
		{
			name:    "splits at a line boundary",
			content: "aaaa\nbbbb\ncccc",
			limit:   10,
			want:    []string{"aaaa\nbbbb\n", "cccc"},
		},
		{
			name:    "long line is split hard at the limit",
			content: longLine,
			limit:   10,
			want:    []string{longLine[:10], longLine[10:20], longLine[20:]},
		},
		{
			name:    "code fence is closed and reopened",
			content: fenceContent,
			limit:   24,
			want:    []string{"```go\nline1\nline2\n```", "```go\nline3\n```"},
		},
		{
			name:    "tilde fence is closed and reopened",
			content: tildesContent,
			limit:   24,
			want:    []string{"~~~\nline1\nline2\n~~~", "~~~\nline3\n~~~"},
		},
		{
			name:    "multibyte content splits on rune boundaries",
			content: multibyte,
			limit:   10,
			want:    []string{strings.Repeat("é", 10), strings.Repeat("é", 10), strings.Repeat("é", 5)},
		},
		{
			name:    "four parts fit without truncation",
			content: exactFourParts,
			limit:   12,
			want: []string{
				"line\nline\n",
				"line\nline\n",
				"line\nline\n",
				"line\nline\n",
			},
		},
		{
			name:    "content beyond four parts is truncated in the last part",
			content: multiLine,
			limit:   12,
			want: []string{
				"line\nline\n",
				"line\nline\n",
				"line\nline\n",
				"line\nline…",
			},
		},
		{
			name:    "truncated last part inside a fence is closed",
			content: fencedLong,
			limit:   40,
			check: func(t *testing.T, parts []string) {
				if len(parts) != 4 {
					t.Fatalf("got %d parts, want 4", len(parts))
				}
				last := parts[len(parts)-1]
				if !strings.Contains(last, "…") {
					t.Fatalf("last part %q is not marked truncated", last)
				}
				if !strings.HasSuffix(last, "```") {
					t.Fatalf("last truncated part %q does not close the fence", last)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parts := SplitMessage(tc.content, tc.limit)
			if len(parts) == 0 || len(parts) > maxMessageParts {
				t.Fatalf("SplitMessage returned %d parts, want 1..%d", len(parts), maxMessageParts)
			}
			for i, part := range parts {
				if !utf8.ValidString(part) {
					t.Fatalf("part %d is not valid UTF-8: %q", i, part)
				}
				if n := utf8.RuneCountInString(part); n > tc.limit {
					t.Fatalf("part %d is %d runes, limit %d", i, n, tc.limit)
				}
			}
			if tc.want != nil && !slices.Equal(parts, tc.want) {
				t.Fatalf("SplitMessage(%q, %d) = %#v, want %#v", tc.content, tc.limit, parts, tc.want)
			}
			if tc.check != nil {
				tc.check(t, parts)
			}
		})
	}
}

func TestThreadMeta(t *testing.T) {
	ticket := model.Ticket{
		Key: "INFRA-123", Title: "  Meta\n threads  ", Status: model.StatusReady, Priority: "high",
		Parent:    &model.TicketRef{Key: "INFRA-96", Title: "Parent", Status: model.StatusInProgress},
		Subtasks:  []model.TicketRef{{Key: "INFRA-124", Title: "Child", Status: model.StatusBacklog}},
		BlockedBy: []model.TicketDependency{{Key: "INFRA-103", Title: "Blocker", Status: model.StatusDone}},
		Blocks:    []model.TicketDependency{{Key: "INFRA-130", Title: "Dependent", Status: model.StatusTriage}},
	}
	got := ThreadMeta(ticket, "https://project.example/", map[string]string{
		"INFRA-96":  "https://discord.com/channels/g/1",
		"INFRA-130": "https://discord.com/channels/g/2",
	})
	want := strings.Join([]string{
		"[INFRA-123 · Meta threads](https://project.example/t/INFRA-123)",
		"status: ready · priority: high",
		"parent: [INFRA-96 · Parent](https://project.example/t/INFRA-96) ([thread](https://discord.com/channels/g/1))",
		"subtasks: [INFRA-124 · Child](https://project.example/t/INFRA-124)",
		"blocked-by: [INFRA-103 · Blocker](https://project.example/t/INFRA-103)",
		"blocks: [INFRA-130 · Dependent](https://project.example/t/INFRA-130) ([thread](https://discord.com/channels/g/2))",
	}, "\n")
	if got != want {
		t.Fatalf("ThreadMeta =\n%s\nwant\n%s", got, want)
	}

	// No relations and no configured public URL still carry the default
	// Projects URL and the status/priority line.
	got = ThreadMeta(model.Ticket{Key: "K-1", Title: "T", Status: model.StatusTriage}, "", nil)
	want = "[K-1 · T](https://project.shamrock.systems/t/K-1)\nstatus: triage · priority: medium"
	if got != want {
		t.Fatalf("default ThreadMeta = %q, want %q", got, want)
	}

	// A large relation list stays one Discord message and marks its trim.
	big := model.Ticket{Key: "BIG-1", Title: strings.Repeat("x", 100), Status: model.StatusReady, Priority: "low"}
	for i := 0; i < 200; i++ {
		big.Subtasks = append(big.Subtasks, model.TicketRef{
			Key: "BIG-" + strings.Repeat("9", 4) + string(rune('A'+i%26)) + "-" + strings.Repeat("0", 3), Title: strings.Repeat("y", 30),
		})
	}
	got = ThreadMeta(big, "https://project.example", nil)
	if n := utf8.RuneCountInString(got); n > maxPostRunes {
		t.Fatalf("ThreadMeta is %d runes, want at most %d", n, maxPostRunes)
	}
	if !strings.Contains(got, "…") {
		t.Fatalf("trimmed meta lacks an ellipsis:\n%s", got)
	}
}

func TestThreadMetaKeys(t *testing.T) {
	ticket := model.Ticket{
		Parent:    &model.TicketRef{Key: "p-1"},
		Subtasks:  []model.TicketRef{{Key: "s-1"}, {Key: "S-1"}},
		BlockedBy: []model.TicketDependency{{Key: "b-1"}},
		Blocks:    []model.TicketDependency{{Key: "b-2"}, {Key: " "}},
	}
	got := threadMetaKeys(ticket)
	want := []string{"P-1", "S-1", "B-1", "B-2"}
	if !slices.Equal(got, want) {
		t.Fatalf("threadMetaKeys = %v, want %v", got, want)
	}
}

func TestSplitMessageFencesBalanced(t *testing.T) {
	content := "intro\n```go\n" + strings.Repeat("fmt.Println(\"hello\")\n", 40) + "```\noutro\n"
	for _, limit := range []int{40, 80, 120, 300} {
		parts := SplitMessage(content, limit)
		if len(parts) > maxMessageParts {
			t.Fatalf("limit %d: got %d parts", limit, len(parts))
		}
		for i, part := range parts {
			if fence := scanFence("", []rune(part)); fence != "" {
				t.Fatalf("limit %d part %d leaves fence %q open:\n%s", limit, i, fence, part)
			}
			if n := utf8.RuneCountInString(part); n > limit {
				t.Fatalf("limit %d part %d is %d runes", limit, i, n)
			}
		}
	}
}
