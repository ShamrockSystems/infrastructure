package observe

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The pi session transcript records the model that answered but not that
// model's context window, which context_pct needs. pi's own model catalog
// knows the windows (including the operator's models.json overrides), so the
// default lookup asks `pi --list-models` and caches a successful answer for
// the runner process. A failure (pi missing during a herdr deploy, a timeout)
// is logged and retried after piModelsRetry; until then context_pct stays 0
// rather than blocking a run. It used to be a sync.Once, so one failure at
// startup left context_pct at 0 until the runner restarted.
var (
	piModelsMu      sync.Mutex
	piModels        map[string]int
	piModelsTriedAt time.Time
	piModelCols     = regexp.MustCompile(`\s{2,}`)
	// loadPiModels is a test seam.
	loadPiModels = loadPiContextWindows
)

const piModelsRetry = 5 * time.Minute

func piContextWindow(provider, model string) int {
	piModelsMu.Lock()
	if piModels == nil && (piModelsTriedAt.IsZero() || time.Since(piModelsTriedAt) >= piModelsRetry) {
		piModelsTriedAt = time.Now()
		if m, err := loadPiModels(); err != nil {
			slog.Warn("observe: pi --list-models failed; context_pct stays 0 until a retry", "err", err, "retry_in", piModelsRetry)
		} else {
			piModels = m
		}
	}
	models := piModels
	piModelsMu.Unlock()
	if models == nil {
		return 0
	}
	if w := models[provider+"\x00"+model]; w > 0 {
		return w
	}
	return models[model]
}

func loadPiContextWindows() (map[string]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pi", "--list-models")
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "PI_OFFLINE=1")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	m := parsePiListModels(string(out))
	if len(m) == 0 {
		return nil, errors.New("no models in the output")
	}
	return m, nil
}

// parsePiListModels reads the table `pi --list-models` prints (provider and
// model ids may contain slashes, e.g. Command Code's deepseek/deepseek-v4.1-flash):
//
//	provider       model                          context  max-out  thinking  images
//	claude-bridge  claude-...                     1M       128K     yes       yes
//	commandcode    deepseek/deepseek-v4.1-flash   1M       65.5K    yes       yes
func parsePiListModels(out string) map[string]int {
	models := map[string]int{}
	for i, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || i == 0 && strings.HasPrefix(line, "provider") {
			continue
		}
		cols := piModelCols.Split(line, -1)
		if len(cols) < 3 {
			continue
		}
		w := parsePiTokenCount(cols[2])
		if w <= 0 {
			continue
		}
		provider, model := strings.TrimSpace(cols[0]), strings.TrimSpace(cols[1])
		if provider == "" || model == "" {
			continue
		}
		if _, ok := models[provider+"\x00"+model]; !ok {
			models[provider+"\x00"+model] = w
		}
		if _, ok := models[model]; !ok {
			models[model] = w
		}
	}
	return models
}

func parsePiTokenCount(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "M"):
		mult = 1_000_000
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		mult = 1_000
		s = strings.TrimSuffix(s, "K")
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f <= 0 {
		return 0
	}
	return int(math.Round(f * mult))
}
