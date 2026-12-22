package service

import (
	"log/slog"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/auditcontent"
	"github.com/tidwall/gjson"
)

func ExtractContentModerationText(protocol string, body []byte) string {
	return ExtractContentModerationInput(protocol, body).Text
}

func ExtractContentModerationInput(protocol string, body []byte) ContentModerationInput {
	input, _, _, _ := extractContentModerationInput(protocol, body)
	return input
}

// extractContentModerationKeywordText mirrors the semantic scan: inbound
// <system-reminder> markup is not a trust boundary, so the local keyword
// matcher inspects the same current direct-user text. It skips the rune
// budget on purpose: a client-supplied reminder block must never be able to
// push a blocked keyword past the truncation point and hide it.
func extractContentModerationKeywordText(protocol string, body []byte) string {
	input, _, _, _ := extractContentModerationInputWithBudget(protocol, body, false)
	return input.Text
}

func extractContentModerationInput(protocol string, body []byte) (ContentModerationInput, bool, []auditcontent.IncompleteReason, error) {
	return extractContentModerationInputWithBudget(protocol, body, true)
}

func extractContentModerationInputWithBudget(protocol string, body []byte, applyRuneBudget bool) (ContentModerationInput, bool, []auditcontent.IncompleteReason, error) {
	document, err := auditcontent.Extract(protocol, body)
	if err != nil {
		return ContentModerationInput{}, false, nil, err
	}
	var parts []string
	for _, segment := range document.Segments {
		if !isModerationDirectUser(protocol, segment.Role, segment.Source, segment.Current) {
			continue
		}
		if text := moderationUserText(segment.Text); text != "" {
			parts = append(parts, text)
		}
	}

	images := make([]string, 0, len(document.Images))
	for _, image := range document.Images {
		if isModerationDirectUser(protocol, image.Role, image.Source, image.Current) {
			images = append(images, image.URL)
		}
	}
	out := ContentModerationInput{
		Text:   normalizeContentModerationText(strings.Join(parts, "\n")),
		Images: normalizeModerationImages(images),
	}
	if applyRuneBudget {
		out.Normalize()
	} else {
		out.Images = normalizeModerationImages(out.Images)
	}
	if document.Incomplete {
		return out, true, auditcontent.SanitizeIncompleteReasons(document.IncompleteReasons), nil
	}
	return out, !out.IsEmpty(), nil, nil
}

func isModerationDirectUser(protocol, role string, source auditcontent.Source, current bool) bool {
	if !current {
		return false
	}
	switch source {
	case auditcontent.SourceMessage, auditcontent.SourceSearchQuery, auditcontent.SourceEmbeddingInput, auditcontent.SourceMediaPrompt,
		// System One has no conversation roles; every client-controlled text is
		// current user input and must be moderated.
		auditcontent.SourceSystemOneInput:
	default:
		return false
	}
	role = strings.ToLower(strings.TrimSpace(role))
	switch protocol {
	case ContentModerationProtocolOpenAIResponses, ContentModerationProtocolOpenAILive, ContentModerationProtocolGemini:
		return role == "user" || role == ""
	default:
		return role == "user"
	}
}

func moderationUserText(text string) string {
	return strings.TrimSpace(text)
}

func isAnthropicSystemReminderText(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>")
}

func normalizeModerationImages(images []string) []string {
	out := make([]string, 0, len(images))
	seen := make(map[string]struct{}, len(images))
	for _, image := range images {
		image = strings.TrimSpace(image)
		if image == "" {
			continue
		}
		if _, ok := seen[image]; ok {
			continue
		}
		seen[image] = struct{}{}
		out = append(out, image)
	}
	return out
}

func limitContentModerationImages(images []string) []string {
	if len(images) <= maxContentModerationInputImages {
		return images
	}
	slog.Warn("content_moderation.images_truncated",
		"image_count", len(images),
		"kept", maxContentModerationInputImages)
	return images[:maxContentModerationInputImages]
}

func normalizeContentModerationText(text string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
}

// InferContentModerationProtocol maps an inbound gateway endpoint (and optional
// request body fallback) to the corresponding content moderation protocol.
func InferContentModerationProtocol(inboundEndpoint string, body []byte) string {
	ep := strings.ToLower(strings.TrimSpace(inboundEndpoint))
	switch {
	case strings.Contains(ep, "/messages"):
		return ContentModerationProtocolAnthropicMessages
	case strings.Contains(ep, "/chat/completions"):
		return ContentModerationProtocolOpenAIChat
	case strings.Contains(ep, "/images"):
		return ContentModerationProtocolOpenAIImages
	case strings.Contains(ep, "/responses"):
		return ContentModerationProtocolOpenAIResponses
	case strings.Contains(ep, ":generatecontent"), strings.Contains(ep, ":streamgeneratecontent"):
		return ContentModerationProtocolGemini
	}
	root := openAIRequestPayloadView(body)
	if root.Exists() && root.IsObject() {
		if root.Get("input").Exists() {
			return ContentModerationProtocolOpenAIResponses
		}
		if root.Get("messages").Exists() {
			if root.Get("system").Exists() || root.Get("metadata.user_id").Exists() {
				return ContentModerationProtocolAnthropicMessages
			}
			return ContentModerationProtocolOpenAIChat
		}
		if root.Get("contents").Exists() {
			return ContentModerationProtocolGemini
		}
		if root.Get("prompt").Exists() {
			return ContentModerationProtocolOpenAIImages
		}
	}
	return ContentModerationProtocolOpenAIResponses
}

// ExtractPostModerationAuditText extracts human-readable audit evidence from a
// request body AFTER an upstream safety/cyber/safeguard hit.
//
// Unlike pre-request ExtractContentModerationText (which intentionally inspects
// only the final item when it is a direct user message to avoid re-moderating
// every tool-loop turn), post-upstream audit walks backwards to recover the
// latest user prompt even when the blocked turn ended on a tool output, and
// attaches a concise trailing [Tool Output] excerpt when present. It also
// unwraps Responses WebSocket response.create envelopes.
func ExtractPostModerationAuditText(protocol string, body []byte) string {
	if len(body) == 0 {
		return ""
	}
	root := openAIRequestPayloadView(body)
	if !root.Exists() || !root.IsObject() {
		return ""
	}
	if strings.TrimSpace(protocol) == "" {
		protocol = InferContentModerationProtocol("", body)
	}

	var latestUserText string
	var trailingToolText string

	switch protocol {
	case ContentModerationProtocolAnthropicMessages:
		latestUserText, trailingToolText = extractPostAuditAnthropicMessages(root.Get("messages"))
	case ContentModerationProtocolOpenAIChat:
		latestUserText, trailingToolText = extractPostAuditOpenAIChat(root.Get("messages"))
	case ContentModerationProtocolOpenAIResponses:
		latestUserText, trailingToolText = extractPostAuditOpenAIResponses(root.Get("input"))
		if latestUserText == "" && trailingToolText == "" && root.Get("messages").Exists() {
			latestUserText, trailingToolText = extractPostAuditOpenAIChat(root.Get("messages"))
		}
	case ContentModerationProtocolOpenAIImages:
		latestUserText = cleanPostAuditMultilineText(root.Get("prompt").String())
	case ContentModerationProtocolGemini:
		latestUserText = extractPostAuditGemini(root.Get("contents"))
	default:
		latestUserText, trailingToolText = extractPostAuditOpenAIResponses(root.Get("input"))
		if latestUserText == "" && trailingToolText == "" {
			latestUserText, trailingToolText = extractPostAuditOpenAIChat(root.Get("messages"))
		}
		if latestUserText == "" && trailingToolText == "" {
			latestUserText = extractPostAuditGemini(root.Get("contents"))
		}
	}

	latestUserText = cleanPostAuditMultilineText(latestUserText)
	trailingToolText = cleanPostAuditMultilineText(trailingToolText)

	switch {
	case latestUserText != "" && trailingToolText != "":
		const userBudget = 2600
		const toolBudget = 1200
		return trimRunes(latestUserText, userBudget) + "\n\n[Tool Output]\n" + trimRunes(trailingToolText, toolBudget)
	case latestUserText != "":
		return latestUserText
	case trailingToolText != "":
		return "[Tool Output]\n" + trailingToolText
	default:
		return ""
	}
}

func extractPostAuditAnthropicMessages(messages gjson.Result) (string, string) {
	if !messages.IsArray() {
		return "", ""
	}
	arr := messages.Array()
	var latestUser, trailingTool string
	for i := len(arr) - 1; i >= 0; i-- {
		msg := arr[i]
		role := strings.ToLower(strings.TrimSpace(msg.Get("role").String()))
		if role != "user" {
			continue
		}
		content := msg.Get("content")
		var userParts []string
		var rawUserParts []string
		var toolParts []string
		collectPostAuditAnthropicContent(content, &userParts, &rawUserParts, &toolParts)

		if trailingTool == "" && latestUser == "" && len(toolParts) > 0 {
			trailingTool = strings.Join(toolParts, "\n")
		}
		userText := cleanPostAuditMultilineText(strings.Join(userParts, "\n"))
		if userText == "" && len(toolParts) == 0 {
			userText = cleanPostAuditMultilineText(strings.Join(rawUserParts, "\n"))
		}
		if userText != "" {
			latestUser = userText
			break
		}
	}
	return latestUser, trailingTool
}

func collectPostAuditAnthropicContent(value gjson.Result, userParts, rawUserParts, toolParts *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		raw := strings.TrimSpace(value.String())
		if raw == "" {
			return
		}
		*rawUserParts = append(*rawUserParts, raw)
		if !isAnthropicSystemReminderText(raw) && !strings.Contains(raw, "<system-reminder>") {
			*userParts = append(*userParts, raw)
		}
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collectPostAuditAnthropicContent(item, userParts, rawUserParts, toolParts)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		switch typ {
		case "tool_result":
			collectPostAuditFlexibleText(value.Get("content"), toolParts, false)
		case "", "text", "input_text", "message":
			if value.Get("text").Exists() {
				raw := strings.TrimSpace(value.Get("text").String())
				if raw != "" {
					*rawUserParts = append(*rawUserParts, raw)
					if !isAnthropicSystemReminderText(raw) && !strings.Contains(raw, "<system-reminder>") {
						*userParts = append(*userParts, raw)
					}
				}
			}
			if value.Get("content").Exists() {
				collectPostAuditAnthropicContent(value.Get("content"), userParts, rawUserParts, toolParts)
			}
		}
	}
}

func extractPostAuditOpenAIChat(messages gjson.Result) (string, string) {
	if !messages.IsArray() {
		return "", ""
	}
	arr := messages.Array()
	var latestUser, trailingTool string
	for i := len(arr) - 1; i >= 0; i-- {
		msg := arr[i]
		role := strings.ToLower(strings.TrimSpace(msg.Get("role").String()))
		switch role {
		case "tool", "function":
			if trailingTool == "" && latestUser == "" {
				var toolParts []string
				collectPostAuditFlexibleText(msg.Get("content"), &toolParts, false)
				trailingTool = cleanPostAuditMultilineText(strings.Join(toolParts, "\n"))
			}
		case "user":
			var filteredParts, rawParts []string
			collectPostAuditFlexibleText(msg.Get("content"), &filteredParts, true)
			userText := cleanPostAuditMultilineText(strings.Join(filteredParts, "\n"))
			if userText == "" {
				collectPostAuditFlexibleText(msg.Get("content"), &rawParts, false)
				userText = cleanPostAuditMultilineText(strings.Join(rawParts, "\n"))
			}
			if userText != "" {
				latestUser = userText
				return latestUser, trailingTool
			}
		}
	}
	return latestUser, trailingTool
}

func extractPostAuditOpenAIResponses(input gjson.Result) (string, string) {
	switch {
	case !input.Exists():
		return "", ""
	case input.Type == gjson.String:
		return cleanPostAuditMultilineText(input.String()), ""
	case input.IsObject():
		return extractPostAuditSingleResponsesItem(input)
	case input.IsArray():
		arr := input.Array()
		var latestUser, trailingTool string
		for i := len(arr) - 1; i >= 0; i-- {
			userText, toolText := extractPostAuditSingleResponsesItem(arr[i])
			if trailingTool == "" && latestUser == "" && toolText != "" {
				trailingTool = toolText
			}
			if userText != "" {
				latestUser = userText
				break
			}
		}
		return latestUser, trailingTool
	default:
		return "", ""
	}
}

func extractPostAuditSingleResponsesItem(item gjson.Result) (string, string) {
	if item.Type == gjson.String {
		return cleanPostAuditMultilineText(item.String()), ""
	}
	if !item.IsObject() {
		return "", ""
	}
	typ := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))

	switch typ {
	case "function_call_output", "custom_tool_call_output", "computer_call_output":
		var toolParts []string
		collectPostAuditFlexibleText(item.Get("output"), &toolParts, false)
		return "", cleanPostAuditMultilineText(strings.Join(toolParts, "\n"))
	case "function_call", "tool_call", "custom_tool_call", "computer_call", "reasoning", "output_text", "item_reference":
		return "", ""
	}
	if role == "tool" || role == "function" {
		var toolParts []string
		collectPostAuditFlexibleText(item.Get("content"), &toolParts, false)
		if len(toolParts) == 0 {
			collectPostAuditFlexibleText(item.Get("output"), &toolParts, false)
		}
		return "", cleanPostAuditMultilineText(strings.Join(toolParts, "\n"))
	}
	if role != "" && role != "user" {
		return "", ""
	}

	var filteredParts, rawParts []string
	collectPostAuditFlexibleText(item.Get("content"), &filteredParts, true)
	if typ == "input_text" || item.Get("text").Exists() {
		collectPostAuditFlexibleText(item.Get("text"), &filteredParts, true)
	}
	userText := cleanPostAuditMultilineText(strings.Join(filteredParts, "\n"))
	if userText == "" {
		collectPostAuditFlexibleText(item.Get("content"), &rawParts, false)
		if typ == "input_text" || item.Get("text").Exists() {
			collectPostAuditFlexibleText(item.Get("text"), &rawParts, false)
		}
		userText = cleanPostAuditMultilineText(strings.Join(rawParts, "\n"))
	}
	return userText, ""
}

func extractPostAuditGemini(contents gjson.Result) string {
	if !contents.IsArray() {
		return ""
	}
	arr := contents.Array()
	for i := len(arr) - 1; i >= 0; i-- {
		item := arr[i]
		role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
		if role != "" && role != "user" {
			continue
		}
		var parts []string
		if p := item.Get("parts"); p.IsArray() {
			p.ForEach(func(_, part gjson.Result) bool {
				if t := strings.TrimSpace(part.Get("text").String()); t != "" {
					parts = append(parts, t)
				}
				return true
			})
		}
		if text := cleanPostAuditMultilineText(strings.Join(parts, "\n")); text != "" {
			return text
		}
	}
	return ""
}

func collectPostAuditFlexibleText(value gjson.Result, parts *[]string, filterReminders bool) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		raw := strings.TrimSpace(value.String())
		if raw == "" {
			return
		}
		if filterReminders && strings.Contains(raw, "<system-reminder>") {
			return
		}
		*parts = append(*parts, raw)
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collectPostAuditFlexibleText(item, parts, filterReminders)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		switch typ {
		case "image_url", "input_image", "image":
			return
		case "tool_result":
			collectPostAuditFlexibleText(value.Get("content"), parts, filterReminders)
		default:
			if value.Get("text").Exists() {
				collectPostAuditFlexibleText(value.Get("text"), parts, filterReminders)
			}
			if value.Get("content").Exists() {
				collectPostAuditFlexibleText(value.Get("content"), parts, filterReminders)
			}
			if value.Get("output").Exists() {
				collectPostAuditFlexibleText(value.Get("output"), parts, filterReminders)
			}
		}
	}
}

func cleanPostAuditMultilineText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	emptyRun := 0
	for _, line := range lines {
		trimmedRight := strings.TrimRight(line, " \t")
		if strings.TrimSpace(trimmedRight) == "" {
			emptyRun++
			if emptyRun <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		emptyRun = 0
		out = append(out, trimmedRight)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
