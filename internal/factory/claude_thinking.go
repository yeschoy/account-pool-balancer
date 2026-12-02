package factory

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

type claudeThinking int

const (
	claudeThinkingBudget claudeThinking = iota
	// claudeThinkingAdaptive refuses thinking.type=enabled with budget_tokens
	// ("Use thinking.type.adaptive and output_config.effort") but accepts
	// disabled.
	claudeThinkingAdaptive
	// claudeThinkingAlways also refuses thinking.type=disabled.
	claudeThinkingAlways
	// claudeThinkingBetweenTools refuses disabled and names between_tools as
	// its lowest setting.
	claudeThinkingBetweenTools
)

var claudeVersion = regexp.MustCompile(`^claude-(?:opus|sonnet|haiku)-(\d+)(?:-(\d{1,2}))?(?:-\d{8})?$`)

// claudeThinkingFor classifies a Factory model id by the matrix measured
// against Factory's Anthropic route on 2026-12-02: every Claude 5.x model,
// Opus 4.7/4.8 and the Fable family are adaptive-only, Sonnet 4.6 and
// Haiku 4.5 still take a budget. Fast ids share their base model's rules.
func claudeThinkingFor(model string) claudeThinking {
	model = strings.TrimSuffix(strings.ToLower(model), "-fast")
	switch {
	case strings.HasPrefix(model, "claude-fable-"), model == "claude-opus-5-5":
		return claudeThinkingAlways
	case model == "claude-sonnet-5-5":
		return claudeThinkingBetweenTools
	}
	m := claudeVersion.FindStringSubmatch(model)
	if m == nil {
		return claudeThinkingBudget
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major >= 5 || major == 4 && minor >= 7 {
		return claudeThinkingAdaptive
	}
	return claudeThinkingBudget
}

// ClaudeEffortForBudget maps an old thinking budget to the effort level an
// adaptive-only model takes in its place.
func ClaudeEffortForBudget(budget int64) string {
	switch {
	case budget <= 4096:
		return "low"
	case budget <= 12288:
		return "medium"
	case budget <= 24576:
		return "high"
	default:
		return "max"
	}
}

// NormalizeClaudeThinking rewrites a Messages body's thinking setting into
// the form the model accepts, so a client written for budget thinking is not
// refused with 400. Only thinking and output_config change, and only when
// the model would refuse what was sent; an explicit output_config.effort
// always wins over a mapped budget.
func NormalizeClaudeThinking(model string, body []byte) ([]byte, bool) {
	kind := claudeThinkingFor(model)
	if kind == claudeThinkingBudget || !bytes.Contains(body, []byte(`"thinking"`)) {
		return body, false
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil || doc == nil {
		return body, false
	}
	var thinking map[string]json.RawMessage
	if json.Unmarshal(doc["thinking"], &thinking) != nil || thinking == nil {
		return body, false
	}
	var typ string
	_ = json.Unmarshal(thinking["type"], &typ)
	effort := ""
	switch typ {
	case "enabled":
		var budget int64
		_ = json.Unmarshal(thinking["budget_tokens"], &budget)
		thinking["type"] = json.RawMessage(`"adaptive"`)
		if budget > 0 {
			effort = ClaudeEffortForBudget(budget)
		}
	case "disabled":
		switch kind {
		case claudeThinkingBetweenTools:
			thinking["type"] = json.RawMessage(`"between_tools"`)
		case claudeThinkingAlways:
			// The model cannot switch thinking off; the least it does is
			// adaptive at low effort.
			thinking["type"] = json.RawMessage(`"adaptive"`)
			effort = "low"
		default:
			return body, false
		}
	default:
		return body, false
	}
	if effort != "" {
		var output map[string]json.RawMessage
		_ = json.Unmarshal(doc["output_config"], &output)
		if output == nil {
			output = map[string]json.RawMessage{}
		}
		var existing string
		_ = json.Unmarshal(output["effort"], &existing)
		if strings.TrimSpace(existing) == "" {
			output["effort"], _ = json.Marshal(effort)
			raw, err := json.Marshal(output)
			if err != nil {
				return body, false
			}
			doc["output_config"] = raw
		}
	}
	delete(thinking, "budget_tokens")
	raw, err := json.Marshal(thinking)
	if err != nil {
		return body, false
	}
	doc["thinking"] = raw
	out, err := json.Marshal(doc)
	if err != nil {
		return body, false
	}
	return out, true
}
