package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"sever_provider/internal/admin"
	"sever_provider/internal/identity"
	"sever_provider/internal/jobstore"
	"sever_provider/internal/provider"
	"sever_provider/internal/provider/piper"
	"sever_provider/internal/scheduler"
	"sever_provider/internal/tenant"
)

func (h *Handler) AnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	started := time.Now()
	var req AnthropicMessageRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Model == "" || len(req.Messages) == 0 {
		writeError(w, 400, "model and messages are required", "invalid_request_error", "missing_parameter")
		return
	}
	setAccessLogModel(r, req.Model)
	if req.ToolChoice != nil && req.ToolChoice.Type == "tool" && !anthropicToolConfigured(req.Tools, req.ToolChoice.Name) {
		writeError(w, 400, "tool_choice references an unknown tool", "invalid_request_error", "tool_not_found")
		return
	}
	if !h.applyReasoningAlias(w, req.Model, &req.ReasoningEffort) {
		return
	}
	stop, stopErr := validateStop(req.StopSequences)
	if stopErr != nil {
		writeError(w, http.StatusBadRequest, stopErr.Error(), "invalid_request_error", "invalid_stop")
		return
	}
	req.StopSequences = stop
	hasImages := false
	for _, message := range req.Messages {
		if message.HasImages() {
			hasImages = true
		}
		for _, part := range message.Parts {
			if part.Type == "image_url" && part.ImageURL != nil && len(part.ImageURL.URL) > 16*1024*1024 {
				writeError(w, http.StatusRequestEntityTooLarge, "image payload too large", "invalid_request_error", "image_too_large")
				return
			}
		}
	}
	if hasImages && (h.Models == nil || !h.Models.HasCapability(req.Model, provider.CapabilityVision)) {
		writeError(w, http.StatusBadRequest, "selected model does not support image inputs", "invalid_request_error", "unsupported_capability")
		return
	}
	sessionID := strings.TrimSpace(r.Header.Get("X-Session-ID"))
	if len(sessionID) > 256 {
		writeError(w, 400, "X-Session-ID is too long", "invalid_request_error", "invalid_session_id")
		return
	}
	if sessionID != "" {
		w.Header().Set("X-Session-ID", sessionID)
	}
	messages := req.Messages
	if sys := anthropicSystemText(req.System); sys != "" {
		messages = append([]provider.Message{{Role: "system", Content: sys}}, messages...)
	}
	chatReq := provider.ChatRequest{
		Model:           req.Model,
		ReasoningEffort: req.ReasoningEffort,
		SessionID:       sessionID,
		Messages:        messages,
		Tools:           anthropicToolsToProvider(req.Tools),
		ToolChoice:      anthropicToolChoiceToProvider(req.ToolChoice),
		MaxTokens:       req.MaxTokens,
		Stop:            req.StopSequences,
		Stream:          req.Stream,
	}
	if req.Stream {
		h.streamAnthropic(w, r.Context(), chatReq)
		return
	}
	resp, err := h.Dispatcher.Chat(r.Context(), chatReq)
	stopReason := "end_turn"
	if err == nil {
		lim := newOutputLimiter(chatReq.Stop, chatReq.MaxTokens)
		resp.Content = lim.feed(resp.Content) + lim.flush()
		if lim.truncated {
			stopReason = "max_tokens"
		} else if lim.stopped {
			stopReason = "stop_sequence"
		} else if len(resp.ToolCalls) > 0 {
			stopReason = "tool_use"
		}
		resp.Usage = provider.ComputeUsage(chatReq.Messages, chatReq.Tools, resp.Content, resp.ReasoningContent, resp.ToolCalls, &resp.Usage)
		h.AITokens.Add(uint64(resp.Usage.TotalTokens))
		if h.Traffic != nil && resp.Usage.TotalTokens > 0 {
			go func(tok int) { _ = h.Traffic.RecordMetrics(context.Background(), time.Now(), 0, int64(tok), 0) }(resp.Usage.TotalTokens)
		}
	}
	if err != nil {
		status, msg, code := maskProviderError(err)
		if h.AuditLog != nil {
			auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer auditCancel()
			_ = h.AuditLog.Record(auditCtx, admin.AuditEvent{
				RequestID: r.Header.Get("X-Request-ID"),
				EventType: "anthropic_message",
				Model:     req.Model,
				Latency:   time.Since(started),
				ErrorKind: code,
				Detail:    msg,
			})
		}
		writeError(w, status, msg, "api_error", code)
		return
	}
	if h.AuditLog != nil {
		auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer auditCancel()
		_ = h.AuditLog.Record(auditCtx, admin.AuditEvent{
			RequestID: r.Header.Get("X-Request-ID"),
			EventType: "anthropic_message",
			Model:     req.Model,
			Latency:   time.Since(started),
			Detail:    "success",
		})
	}
	var contentBlocks []map[string]any
	if resp.ReasoningContent != "" {
		contentBlocks = append(contentBlocks, map[string]any{
			"type":      "thinking",
			"thinking":  resp.ReasoningContent,
			"signature": "",
		})
	}
	// A tool-only turn carries no text block; a truncated turn keeps the partial
	// text and drops the tool calls, whose arguments would be incomplete.
	if resp.Content != "" || len(resp.ToolCalls) == 0 {
		contentBlocks = append(contentBlocks, map[string]any{
			"type": "text",
			"text": resp.Content,
		})
	}
	if stopReason == "tool_use" {
		for _, tc := range resp.ToolCalls {
			contentBlocks = append(contentBlocks, anthropicToolUseBlock(tc))
		}
	}
	writeJSON(w, 200, map[string]any{
		"id":            resp.ID,
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":  resp.Usage.PromptTokens,
			"output_tokens": resp.Usage.CompletionTokens,
		},
	})
}

func (h *Handler) streamAnthropic(w http.ResponseWriter, ctx context.Context, req provider.ChatRequest) {
	stream, err := h.Dispatcher.StreamChat(ctx, req)
	if err != nil {
		status, msg, code := maskProviderError(err)
		writeError(w, status, msg, "api_error", code)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported", "server_error", "streaming_unsupported")
		return
	}
	setSSEHeaders(w)
	id := "msg_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	send := func(event string, payload any) {
		b, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		flusher.Flush()
	}
	inputTokens := provider.ComputeUsage(req.Messages, req.Tools, "", "", nil, nil).PromptTokens
	send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": req.Model, "content": []any{}, "stop_reason": nil,
		"usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 0},
	}})
	thinkingStarted := false
	thinkingOpen := false
	textStarted := false
	blockIndex := 0
	var streamContent strings.Builder
	var streamReasoning strings.Builder
	var streamToolCalls []provider.ToolCall
	var streamUsage *provider.Usage
	lim := newOutputLimiter(req.Stop, req.MaxTokens)
	// finish closes the open block, emits any tool_use blocks gathered from the
	// Done chunk and terminates the message. Adapters buffer tool calls and
	// release them whole on the final chunk, so one input_json_delta per call is
	// enough. Truncated turns never emit tool_use: their arguments may be cut.
	finish := func(stopReason string, toks provider.Usage) {
		if thinkingOpen {
			// Anthropic typed SDKs require a signature on every thinking block;
			// web providers expose no signature, so emit an empty one.
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": blockIndex, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
			thinkingOpen = false
		}
		if thinkingStarted || textStarted {
			send("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIndex})
			blockIndex++
		}
		if stopReason == "tool_use" {
			for _, tc := range streamToolCalls {
				partial, _ := json.Marshal(toolInputObject(tc.Function.Arguments))
				send("content_block_start", map[string]any{"type": "content_block_start", "index": blockIndex, "content_block": map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": map[string]any{}}})
				send("content_block_delta", map[string]any{"type": "content_block_delta", "index": blockIndex, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(partial)}})
				send("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIndex})
				blockIndex++
			}
		}
		send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": toks.CompletionTokens}})
		send("message_stop", map[string]any{"type": "message_stop"})
		h.AITokens.Add(uint64(toks.TotalTokens))
		if h.Traffic != nil && toks.TotalTokens > 0 {
			go func(tok int) { _ = h.Traffic.RecordMetrics(context.Background(), time.Now(), 0, int64(tok), 0) }(toks.TotalTokens)
		}
	}
	for chunk := range stream {
		if chunk.Err != nil {
			status, msg, code := maskProviderError(chunk.Err)
			send("error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": msg, "code": code}})
			_ = status
			return
		}
		content := chunk.Content
		if lim != nil {
			content = lim.feed(content)
			if chunk.Done {
				content += lim.flush()
			}
			if lim.Done() && content == "" && !chunk.Done {
				continue
			}
		}
		streamContent.WriteString(content)
		streamReasoning.WriteString(chunk.ReasoningContent)
		if len(chunk.ToolCalls) > 0 {
			streamToolCalls = append(streamToolCalls, chunk.ToolCalls...)
		}
		if chunk.Usage != nil {
			streamUsage = chunk.Usage
		}
		if chunk.ReasoningContent != "" {
			if !thinkingStarted {
				thinkingStarted = true
				thinkingOpen = true
				send("content_block_start", map[string]any{"type": "content_block_start", "index": blockIndex, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
			}
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": blockIndex, "delta": map[string]any{"type": "thinking_delta", "thinking": chunk.ReasoningContent}})
		}
		if content != "" {
			if thinkingStarted && !textStarted {
				if thinkingOpen {
					send("content_block_delta", map[string]any{"type": "content_block_delta", "index": blockIndex, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
					thinkingOpen = false
				}
				send("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIndex})
				blockIndex++
			}
			if !textStarted {
				textStarted = true
				send("content_block_start", map[string]any{"type": "content_block_start", "index": blockIndex, "content_block": map[string]any{"type": "text", "text": ""}})
			}
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": blockIndex, "delta": map[string]any{"type": "text_delta", "text": content}})
		}
		if chunk.Done {
			stopReason := "end_turn"
			switch {
			case lim.truncated:
				stopReason = "max_tokens"
			case lim.stopped:
				stopReason = "stop_sequence"
			case len(streamToolCalls) > 0:
				stopReason = "tool_use"
			}
			finish(stopReason, provider.ComputeUsage(req.Messages, req.Tools, streamContent.String(), streamReasoning.String(), streamToolCalls, streamUsage))
			return
		}
	}
	stopReason := "end_turn"
	switch {
	case lim.truncated:
		stopReason = "max_tokens"
	case lim.stopped:
		stopReason = "stop_sequence"
	case len(streamToolCalls) > 0:
		stopReason = "tool_use"
	}
	finish(stopReason, provider.ComputeUsage(req.Messages, req.Tools, streamContent.String(), streamReasoning.String(), streamToolCalls, streamUsage))
}

func (h *Handler) VideoGenerations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	started := time.Now()
	var req VideoGenerationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Model == "" || req.Prompt == "" {
		writeError(w, 400, "model and prompt are required", "invalid_request_error", "missing_parameter")
		return
	}
	setAccessLogModel(r, req.Model)
	if h.Models == nil {
		writeError(w, 503, "model registry is unavailable", "server_error", "models_unavailable")
		return
	}
	spec, configured := h.Models.Get(req.Model)
	hasVideo := false
	if configured {
		for _, cap := range spec.Capabilities {
			if cap == provider.CapabilityVideo {
				hasVideo = true
				break
			}
		}
	}
	if !configured || !hasVideo {
		writeError(w, 422, "requested video model is not configured", "invalid_request_error", "model_not_configured")
		return
	}
	if h.Jobs == nil {
		writeError(w, 503, "job store is unavailable", "server_error", "job_store_unavailable")
		return
	}
	payload, _ := json.Marshal(req)
	job := &jobstore.Job{Type: "video", Kind: "video", Model: req.Model, OwnerKeyID: tenant.ID(r.Context()), Payload: payload, InputJSON: string(payload)}
	if err := h.Jobs.Create(r.Context(), job); err != nil {
		if h.AuditLog != nil {
			_ = h.AuditLog.Record(r.Context(), admin.AuditEvent{
				RequestID: r.Header.Get("X-Request-ID"),
				EventType: "video_job_create",
				Model:     req.Model,
				Latency:   time.Since(started),
				ErrorKind: "job_store_failed",
				Detail:    err.Error(),
			})
		}
		writeError(w, 500, "failed to create video job", "server_error", "job_store_failed")
		return
	}
	if h.AuditLog != nil {
		_ = h.AuditLog.Record(r.Context(), admin.AuditEvent{
			RequestID: r.Header.Get("X-Request-ID"),
			EventType: "video_job_create",
			Model:     req.Model,
			Latency:   time.Since(started),
			Detail:    "job_id=" + job.ID,
		})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": job.ID, "status": string(job.Status), "status_url": "/v1/videos/tasks/" + job.ID})
}

func (h *Handler) VideoTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	id := path.Base(strings.TrimSuffix(r.URL.Path, "/"))
	if h.Jobs == nil {
		writeError(w, 503, "job store is unavailable", "server_error", "job_store_unavailable")
		return
	}
	job, err := h.Jobs.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, jobstore.ErrNotFound) || errors.Is(err, context.Canceled) {
			writeError(w, 404, "video task not found", "invalid_request_error", "not_found")
			return
		}
		writeError(w, 500, "failed to read video task", "server_error", "job_store_failed")
		return
	}
	if job.Kind != "video" && job.Type != "video" {
		writeError(w, http.StatusNotFound, "video task not found", "invalid_request_error", "not_found")
		return
	}
	if !jobOwnedByRequest(r, job) {
		writeError(w, http.StatusNotFound, "video task not found", "invalid_request_error", "not_found")
		return
	}
	setAccessLogModel(r, job.Model)
	writeJobResponse(w, job)
}

func (h *Handler) Files(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if h.MediaStore == nil {
		writeError(w, 503, "file store is unavailable", "server_error", "file_store_unavailable")
		return
	}
	id := path.Base(strings.TrimPrefix(r.URL.Path, "/v1/files/"))
	f, err := h.MediaStore.Open(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", h.MediaStore.ContentType(id))
	http.ServeContent(w, r, id, time.Time{}, f)
}

func (h *Handler) TTSVoices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	byID := make(map[string]map[string]any)
	local := make(map[string]piper.Voice)
	if h.Dispatcher != nil && h.Dispatcher.Adapters != nil {
		if adapter, ok := h.Dispatcher.Adapters.Get("piper_local"); ok {
			if discovered, ok := adapter.(interface{ Voices() []piper.Voice }); ok {
				for _, voice := range discovered.Voices() {
					local[voice.ID] = voice
				}
			}
		}
	}
	if h.Models != nil {
		for _, spec := range h.Models.List() {
			if !strings.HasPrefix(spec.ID, "piper:") {
				continue
			}
			voiceID := strings.TrimPrefix(spec.ID, "piper:")
			enabled := h.Settings == nil || h.Settings.GetBool(r.Context(), "tts.voice."+voiceID+".enabled", true)
			byID[voiceID] = map[string]any{"voice_id": voiceID, "name": voiceID, "engine": "piper", "language": piperLanguage(voiceID), "available": enabled && h.modelAvailable(spec), "enabled": enabled}
		}
	}
	for voiceID, voice := range local {
		if _, ok := byID[voiceID]; !ok {
			enabled := h.Settings == nil || h.Settings.GetBool(r.Context(), "tts.voice."+voiceID+".enabled", true)
			byID[voiceID] = map[string]any{"voice_id": voiceID, "name": voice.Name, "engine": voice.Engine, "language": voice.Language, "available": enabled && h.modelAvailable(scheduler.ModelSpec{ID: "piper:" + voiceID, Provider: "piper_local"}), "enabled": enabled}
		}
	}
	if h.Workers != nil {
		for _, worker := range h.Workers.Snapshot() {
			for _, model := range append([]string{worker.Model}, worker.Models...) {
				if !strings.HasPrefix(model, "piper:") {
					continue
				}
				voiceID := strings.TrimPrefix(model, "piper:")
				if _, ok := byID[voiceID]; !ok {
					enabled := h.Settings == nil || h.Settings.GetBool(r.Context(), "tts.voice."+voiceID+".enabled", true)
					byID[voiceID] = map[string]any{"voice_id": voiceID, "name": voiceID, "engine": "piper", "language": piperLanguage(voiceID), "available": enabled && h.Workers.Available(model), "enabled": enabled, "remote": true}
				}
			}
		}
	}
	voiceIDs := make([]string, 0, len(byID))
	for voiceID := range byID {
		voiceIDs = append(voiceIDs, voiceID)
	}
	sort.Strings(voiceIDs)
	voices := make([]map[string]any, 0, len(byID)+3)
	for _, voiceID := range voiceIDs {
		voices = append(voices, byID[voiceID])
	}
	voices = append(voices,
		map[string]any{"voice_id": "vi_male", "name": "TikTok Vietnamese Male", "engine": "tiktok", "language": "vi", "available": h.tiktokReady()},
		map[string]any{"voice_id": "BV074_streaming", "name": "TikTok Vietnamese Female", "engine": "tiktok", "language": "vi", "available": h.tiktokReady()},
		map[string]any{"voice_id": "BV075_streaming", "name": "TikTok Vietnamese Male", "engine": "tiktok", "language": "vi", "available": h.tiktokReady()},
	)
	writeJSON(w, 200, map[string]any{"voices": voices})
}

func piperLanguage(voiceID string) string {
	lower := strings.ToLower(voiceID)
	switch {
	case strings.HasPrefix(lower, "th_"), strings.Contains(lower, "thai"):
		return "th"
	case strings.HasPrefix(lower, "khmer"), strings.Contains(lower, "km_"):
		return "km"
	default:
		return "vi"
	}
}

func (h *Handler) providerHasCredential(providerName string) bool {
	source := h.Credentials
	if source == nil && h.Dispatcher != nil {
		source = h.Dispatcher.Credentials
	}
	if source == nil {
		return false
	}
	creds, err := source.List(context.Background(), providerName)
	if err != nil {
		return false
	}
	for _, c := range creds {
		if c.Status == identity.StatusHealthy || c.Status == identity.StatusDegraded {
			return true
		}
	}
	return false
}

func (h *Handler) tiktokReady() bool {
	return h.providerHasCredential("tiktok_api")
}

func (h *Handler) TTSGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	started := time.Now()
	var req TTSGenerateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Text == "" || req.VoiceID == "" {
		writeError(w, 400, "text and voice_id are required", "invalid_request_error", "missing_parameter")
		return
	}
	model := "piper:" + req.VoiceID
	if req.Engine == "tiktok" || strings.HasPrefix(req.VoiceID, "BV") || req.VoiceID == "vi_male" {
		model = "tiktok:" + req.VoiceID
	}
	setAccessLogModel(r, model)
	if h.Models == nil {
		writeError(w, 503, "model registry is unavailable", "server_error", "models_unavailable")
		return
	}
	spec, configured := h.Models.Get(model)
	hasSpeech := false
	if configured {
		for _, cap := range spec.Capabilities {
			if cap == provider.CapabilitySpeech {
				hasSpeech = true
				break
			}
		}
	}
	remotePiper := strings.HasPrefix(model, "piper:") && h.Workers != nil && h.Workers.Available(model)
	if (!configured || !hasSpeech) && !remotePiper {
		writeError(w, 422, "requested TTS voice is not configured", "invalid_request_error", "voice_not_configured")
		return
	}
	if strings.HasPrefix(model, "piper:") && h.Settings != nil && !h.Settings.GetBool(r.Context(), "tts.voice."+req.VoiceID+".enabled", true) {
		writeError(w, 409, "requested Piper voice is disabled in settings", "invalid_request_error", "voice_disabled")
		return
	}
	if h.Jobs == nil {
		writeError(w, 503, "job store is unavailable", "server_error", "job_store_unavailable")
		return
	}
	h.recordVoiceRequest(req.VoiceID)
	payload, _ := json.Marshal(req)
	job := &jobstore.Job{Type: "tts", Kind: "tts", Model: model, Engine: req.Engine, OwnerKeyID: tenant.ID(r.Context()), Payload: payload, InputJSON: string(payload)}
	if err := h.Jobs.Create(r.Context(), job); err != nil {
		if h.AuditLog != nil {
			_ = h.AuditLog.Record(r.Context(), admin.AuditEvent{
				RequestID: r.Header.Get("X-Request-ID"),
				EventType: "tts_job_create",
				Model:     model,
				Latency:   time.Since(started),
				ErrorKind: "job_store_failed",
				Detail:    err.Error(),
			})
		}
		writeError(w, 500, "failed to create TTS job", "server_error", "job_store_failed")
		return
	}
	if h.AuditLog != nil {
		_ = h.AuditLog.Record(r.Context(), admin.AuditEvent{
			RequestID: r.Header.Get("X-Request-ID"),
			EventType: "tts_job_create",
			Model:     model,
			Latency:   time.Since(started),
			Detail:    "job_id=" + job.ID,
		})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": job.ID, "status": string(job.Status), "engine": req.Engine, "status_url": "/api/tts/jobs/" + job.ID})
}

func (h *Handler) TTSJob(w http.ResponseWriter, r *http.Request) {
	id := path.Base(strings.TrimSuffix(r.URL.Path, "/"))
	if strings.HasSuffix(r.URL.Path, "/audio") {
		id = path.Base(strings.TrimSuffix(r.URL.Path, "/audio"))
	}
	if h.Jobs == nil {
		writeError(w, 503, "job store is unavailable", "server_error", "job_store_unavailable")
		return
	}
	job, err := h.Jobs.Get(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !jobOwnedByRequest(r, job) {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/audio") {
		if job.Status != jobstore.COMPLETED || job.OutputPath == "" || h.MediaStore == nil {
			writeError(w, http.StatusConflict, "audio is not ready", "invalid_request_error", "audio_not_ready")
			return
		}
		f, openErr := h.MediaStore.Open(job.OutputPath)
		if openErr != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", job.OutputMIME)
		http.ServeContent(w, r, id, time.Time{}, f)
		return
	}
	setAccessLogModel(r, job.Model)
	writeJobResponse(w, job)
}

func (h *Handler) LLMJobCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	started := time.Now()
	var req AsyncJobRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Prompt == "" {
		writeError(w, 400, "prompt is required", "invalid_request_error", "missing_parameter")
		return
	}
	setAccessLogModel(r, req.Model)
	if h.Jobs == nil {
		writeError(w, 503, "job store is unavailable", "server_error", "job_store_unavailable")
		return
	}
	payload, _ := json.Marshal(req)
	job := &jobstore.Job{Type: "llm", Kind: "chat", Model: req.Model, OwnerKeyID: tenant.ID(r.Context()), Payload: payload, InputJSON: string(payload)}
	if err := h.Jobs.Create(r.Context(), job); err != nil {
		if h.AuditLog != nil {
			_ = h.AuditLog.Record(r.Context(), admin.AuditEvent{
				RequestID: r.Header.Get("X-Request-ID"),
				EventType: "llm_job_create",
				Model:     req.Model,
				Latency:   time.Since(started),
				ErrorKind: "job_store_failed",
				Detail:    err.Error(),
			})
		}
		writeError(w, 500, "failed to create LLM job", "server_error", "job_store_failed")
		return
	}
	if h.AuditLog != nil {
		_ = h.AuditLog.Record(r.Context(), admin.AuditEvent{
			RequestID: r.Header.Get("X-Request-ID"),
			EventType: "llm_job_create",
			Model:     req.Model,
			Latency:   time.Since(started),
			Detail:    "job_id=" + job.ID,
		})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": job.ID, "status": string(job.Status)})
}

func (h *Handler) LLMJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	id := path.Base(strings.TrimSuffix(r.URL.Path, "/"))
	if h.Jobs == nil {
		writeError(w, 503, "job store is unavailable", "server_error", "job_store_unavailable")
		return
	}
	job, err := h.Jobs.Get(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !jobOwnedByRequest(r, job) {
		http.NotFound(w, r)
		return
	}
	setAccessLogModel(r, job.Model)
	writeJobResponse(w, job)
}

func (h *Handler) WorkerWebSocket(w http.ResponseWriter, r *http.Request) {
	if h.Workers == nil {
		http.Error(w, "worker hub is unavailable", http.StatusServiceUnavailable)
		return
	}
	h.Workers.ServeHTTP(w, r)
}

// anthropicSystemText flattens the Anthropic "system" field (a string or an
// array of text blocks) into plain text.
func anthropicSystemText(v any) string {
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	case []any:
		var parts []string
		for _, item := range s {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, strings.TrimSpace(t))
				}
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}
