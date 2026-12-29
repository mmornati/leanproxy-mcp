package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/bouncer"
	"github.com/mmornati/leanproxy-mcp/pkg/bouncer/injection"
	"github.com/mmornati/leanproxy-mcp/pkg/toolpin"
)

// Prompt and resource listings.
//
// prompts/list, resources/list and resources/templates/list return names,
// titles, descriptions and URIs written by the upstream servers. Clients
// put them in front of the model the same way they do tool descriptions,
// which tool pinning covers; these had no check at all.
//
// Each entry is checked on its own, with every string value it holds:
//
//   - by the injection classifier, under the response policy
//     (response_policies): an entry whose score selects any action other
//     than log is withheld;
//   - by the tool-poisoning scanner (pkg/toolpin: its own patterns, hidden
//     bidi-control and tag characters): an entry with a high-severity
//     finding is withheld, whatever the response policy says.
//
// Withholding removes the entry from the list and logs it; the other
// entries, the cursor and every other byte of the result are kept. There
// is no "annotate" or "redact" for a listing: an entry is either shown as
// the server wrote it or not shown. A listing without a flagged entry is
// forwarded byte for byte.
//
// It runs when the guard classifies responses (injection.enabled, and
// scan_responses not false).

var listScanner = sync.OnceValue(func() *toolpin.Scanner {
	return toolpin.NewScanner(toolpin.ScannerOptions{})
})

// listArrayKey is the member of a listing result that holds the entries.
func listArrayKey(method string) string {
	switch method {
	case MethodPromptsList:
		return "prompts"
	case MethodResourcesList:
		return "resources"
	case MethodResourcesTemplatesList:
		return "resourceTemplates"
	}
	return ""
}

func (st *injectionState) checkList(ctx context.Context, req *Request, resp *Response) *Response {
	key := listArrayKey(req.Method)
	if key == "" {
		return resp
	}
	result := resp.Result
	arrStart, arrEnd := -1, -1
	if !bouncer.WalkJSONObjectMembers(result, func(k []byte, start, end int) {
		if string(k) == key && result[start] == '[' {
			arrStart, arrEnd = start, end
		}
	}) || arrStart < 0 {
		return resp
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(result[arrStart:arrEnd], &entries); err != nil {
		return resp
	}
	// One deadline for all the judge calls of a listing: with a judge
	// configured, hundreds of borderline entries must not each wait for
	// it. Past the deadline the regex score stands (see classify).
	ctx, cancel := context.WithTimeout(ctx, listJudgeBudget)
	defer cancel()
	kept := make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		if reason := st.listEntryFlag(ctx, entry); reason != "" {
			slog.Warn("injection: listing entry withheld",
				"method", req.Method, "entry", listEntryLabel(entry), "reason", reason)
			RecordInjectionDetection(ctx, "withhold")
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == len(entries) {
		return resp
	}
	arr, err := json.Marshal(kept)
	if err != nil {
		return resp
	}
	out := make([]byte, 0, len(result)-(arrEnd-arrStart)+len(arr))
	out = append(out, result[:arrStart]...)
	out = append(out, arr...)
	out = append(out, result[arrEnd:]...)
	c := *resp
	c.Result = out
	return &c
}

// listEntryFlag returns why entry must be withheld ("" to keep it).
func (st *injectionState) listEntryFlag(ctx context.Context, entry json.RawMessage) string {
	if res, _, ok := st.classify(ctx, entry, scanList, false); ok && res.RiskScore > 0 {
		if action := st.responses.Dispatch(res); action.Action != injection.ActionLog {
			return "injection patterns: " + matchNames(res)
		}
	}
	return poisoningFlag(listScanner().Scan(toolpin.Definition{Annotations: entry}, nil))
}

// listJudgeBudget is the total time the judge may take for one listing.
const listJudgeBudget = 10 * time.Second

// scannerOwnRules are the scanner findings that do not come from a pattern.
var scannerOwnRules = map[string]bool{
	"hidden-unicode": true, "invisible-unicode": true, "external-url": true,
	"base64-blob": true, "long-description": true, "combined-signals": true,
}

// poisoningFlag returns why the poisoning scan withholds an entry ("" when
// it does not):
//
//   - a high-severity finding of the scanner itself (hidden characters) or
//     of a poisoning pattern;
//   - two or more pattern findings of medium severity or higher, at least
//     one of them a poisoning pattern.
//
// The scanner also runs the guard's patterns ("injection/<name>"). Those
// were just judged under the operator's response policy: they count
// toward the two, but never decide alone.
func poisoningFlag(findings []toolpin.Finding) string {
	patterns, poison := 0, ""
	for _, f := range findings {
		if !f.Severity.AtLeast(toolpin.SeverityMedium) {
			continue
		}
		injectionRule := strings.HasPrefix(f.Rule, "injection/")
		switch {
		case f.Rule == "combined-signals":
			continue // derived from the others, counted here directly
		case scannerOwnRules[f.Rule]:
			if f.Severity == toolpin.SeverityHigh {
				return "poisoning scan: " + f.Rule
			}
			continue
		case !injectionRule && f.Severity == toolpin.SeverityHigh:
			return "poisoning scan: " + f.Rule
		}
		patterns++
		if !injectionRule && poison == "" {
			poison = f.Rule
		}
	}
	if patterns >= 2 && poison != "" {
		return "poisoning scan: " + poison + " with other findings"
	}
	return ""
}

// listEntryLabel names an entry in logs: its name or URI, made safe to
// print and cut short.
func listEntryLabel(entry json.RawMessage) string {
	var e struct {
		Name        string `json:"name"`
		URI         string `json:"uri"`
		URITemplate string `json:"uriTemplate"`
	}
	_ = json.Unmarshal(entry, &e)
	label := e.Name
	if label == "" {
		label = e.URI
	}
	if label == "" {
		label = e.URITemplate
	}
	if clean, changed := toolpin.StripInvisible(label); changed {
		label = clean
	}
	label = string(bytes.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, []byte(label)))
	if len(label) > 120 {
		label = label[:120] + "…"
	}
	return label
}
