package injection

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

type Action string

const (
	ActionBlock      Action = "block"
	ActionQuarantine Action = "quarantine"
	ActionRedact     Action = "redact"
	ActionLog        Action = "log"
	// ActionAnnotate (responses only) prepends a warning to the output and
	// forwards it otherwise unchanged.
	ActionAnnotate Action = "annotate"
)

type Rule struct {
	MinRisk int    `yaml:"min_risk"`
	MaxRisk int    `yaml:"max_risk"`
	Action  Action `yaml:"action"`
}

// ActionResult is the decision of the dispatcher. The dispatcher only
// decides and records (quarantine files, logs); applying an action to a
// message (redacting the matching spans, annotating or blocking a
// response) is up to the caller, which knows the message's structure.
type ActionResult struct {
	Action        Action `json:"action"`
	Message       string `json:"message,omitempty"`
	RiskScore     int    `json:"risk_score"`
	QuarantineID  string `json:"quarantine_id,omitempty"`
	QuarantineDir string `json:"-"`
}

type Dispatcher struct {
	rules         []Rule
	quarantineDir string
}

func DefaultRules() []Rule {
	return []Rule{
		{MinRisk: 80, MaxRisk: 100, Action: ActionBlock},
		{MinRisk: 50, MaxRisk: 79, Action: ActionQuarantine},
		{MinRisk: 1, MaxRisk: 49, Action: ActionLog},
	}
}

func NewDispatcher(rules []Rule) *Dispatcher {
	if rules == nil {
		rules = DefaultRules()
	}
	qDir := defaultQuarantineDir()
	startQuarantineRetention(qDir)
	return &Dispatcher{
		rules:         rules,
		quarantineDir: qDir,
	}
}

func NewDispatcherWithQuarantineDir(rules []Rule, quarantineDir string) *Dispatcher {
	if rules == nil {
		rules = DefaultRules()
	}
	startQuarantineRetention(quarantineDir)
	return &Dispatcher{
		rules:         rules,
		quarantineDir: quarantineDir,
	}
}

func defaultQuarantineDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		// Never the shared temporary directory itself (see
		// quarantineFallbackDir). Without a usable directory there is no
		// quarantine: the action falls back to blocking.
		dir, fbErr := quarantineFallbackDir(os.TempDir())
		if fbErr != nil {
			slog.Error("injection: no home directory and no usable temporary quarantine directory: payloads to quarantine will be blocked", "home_error", err, "error", fbErr)
			return ""
		}
		slog.Warn("injection: cannot determine home dir, quarantining under the temporary directory", "path", dir, "error", err)
		return dir
	}
	return filepath.Join(home, ".leanproxy", "quarantine")
}

func (d *Dispatcher) Rules() []Rule {
	result := make([]Rule, len(d.rules))
	copy(result, d.rules)
	return result
}

func (d *Dispatcher) Dispatch(result Result) ActionResult {
	risk := result.RiskScore
	for _, rule := range d.rules {
		if risk >= rule.MinRisk && (rule.MaxRisk == 0 || risk <= rule.MaxRisk) {
			return d.applyAction(rule.Action, result)
		}
	}
	return ActionResult{
		Action:    ActionLog,
		Message:   "no matching rule, logging",
		RiskScore: risk,
	}
}

func (d *Dispatcher) applyAction(action Action, result Result) ActionResult {
	switch action {
	case ActionBlock:
		return d.block(result)
	case ActionQuarantine:
		return d.quarantine(result)
	case ActionRedact:
		return d.redact(result)
	case ActionLog:
		return d.logOnly(result)
	case ActionAnnotate:
		return ActionResult{Action: ActionAnnotate, Message: "annotated", RiskScore: result.RiskScore}
	default:
		return d.logOnly(result)
	}
}

func (d *Dispatcher) block(result Result) ActionResult {
	slog.Error("injection: blocked high-risk payload",
		"risk_score", result.RiskScore,
		"matches", len(result.Matches),
	)
	return ActionResult{
		Action:    ActionBlock,
		Message:   fmt.Sprintf("BLOCKED: payload risk score %d exceeds threshold", result.RiskScore),
		RiskScore: result.RiskScore,
	}
}

func (d *Dispatcher) quarantine(result Result) ActionResult {
	id := uuid.New().String()
	qDir := d.quarantineDir
	if qDir == "" {
		slog.Error("injection: no quarantine directory, blocking instead")
		return d.block(result)
	}
	if err := os.MkdirAll(qDir, 0700); err != nil {
		slog.Error("injection: cannot create quarantine dir", "path", qDir, "error", err)
		return d.block(result)
	}

	qPath := filepath.Join(qDir, id+".json")
	// The payload is kept for whoever investigates the detection, not to
	// be replayed: past QuarantineMaxPayloadBytes its head is enough, with
	// the size and hash of the whole to tell two payloads apart.
	payload, truncated := truncateQuarantinePayload(result.Payload)
	qEntry := quarantineEntry{
		ID:        id,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		RiskScore: result.RiskScore,
		Payload:   payload,
		Matches:   result.Matches,
	}
	if truncated {
		sum := sha256.Sum256([]byte(result.Payload))
		qEntry.PayloadTruncated = true
		qEntry.PayloadBytes = len(result.Payload)
		qEntry.PayloadSHA256 = hex.EncodeToString(sum[:])
		qEntry.MatchExcerpts = quarantineExcerpts(result.Payload)
	}

	data, err := json.MarshalIndent(qEntry, "", "  ")
	if err != nil {
		slog.Error("injection: failed to marshal quarantine entry", "error", err)
		return d.block(result)
	}

	if err := os.WriteFile(qPath, data, 0600); err != nil {
		slog.Error("injection: failed to write quarantine file", "path", qPath, "error", err)
		return d.block(result)
	}
	noteQuarantineWrite(qDir, int64(len(data)))

	slog.Warn("injection: payload quarantined",
		"id", id,
		"risk_score", result.RiskScore,
		"path", qPath,
	)

	return ActionResult{
		Action:        ActionQuarantine,
		Message:       fmt.Sprintf("quarantine ID %s", id),
		RiskScore:     result.RiskScore,
		QuarantineID:  id,
		QuarantineDir: qDir,
	}
}

// redact decides the redact action. The caller replaces only the matching
// spans inside string values, so the message stays valid JSON (#315); the
// dispatcher no longer produces a replacement payload.
func (d *Dispatcher) redact(result Result) ActionResult {
	slog.Warn("injection: redacting matching spans",
		"risk_score", result.RiskScore,
		"matches", len(result.Matches),
	)
	return ActionResult{
		Action:    ActionRedact,
		Message:   "matching spans redacted",
		RiskScore: result.RiskScore,
	}
}

func (d *Dispatcher) logOnly(result Result) ActionResult {
	slog.Debug("injection: low-risk payload logged",
		"risk_score", result.RiskScore,
		"matches", len(result.Matches),
	)
	return ActionResult{
		Action:    ActionLog,
		Message:   "forwarded",
		RiskScore: result.RiskScore,
	}
}

func (d *Dispatcher) QuarantineDir() string {
	return d.quarantineDir
}

type ActionCounts struct {
	Block      int `json:"block"`
	Quarantine int `json:"quarantine"`
	Redact     int `json:"redact"`
	Log        int `json:"log"`
	Total      int `json:"total"`
}
