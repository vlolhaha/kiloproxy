package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// upstreamModel is the real model on the Kilo gateway. It is hidden from
// clients: only the public aliases are listed, and requests that use an alias
// are forwarded as upstreamModel. Responses sent back to the client carry the
// alias again.
const upstreamModel = "kilo-auto/free"

// modelAliases maps each public model name to the upstream model.
var modelAliases = map[string]string{
	"auto/asnyctas": upstreamModel,
	"auto/auto":     upstreamModel,
}

// publicModelIDs is the model list returned to clients.
var publicModelIDs = []string{"auto/asnyctas", "auto/auto"}

const modelCreated = 1735689600

func modelEntry(id string) map[string]any {
	return map[string]any{
		"id":       id,
		"object":   "model",
		"created":  modelCreated,
		"owned_by": "kiloproxy",
	}
}

// marshalNoEscape encodes v without escaping <, > and & so prompt content in
// forwarded JSON stays readable (and identical in meaning).
func marshalNoEscape(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// rewriteModelField changes the top-level "model" field from one value to
// another. All other JSON fields are preserved. It returns data unchanged when
// there is nothing to rewrite.
func rewriteModelField(data []byte, from, to string) []byte {
	if len(data) == 0 || from == "" || to == "" || !json.Valid(data) {
		return data
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return data
	}
	raw, ok := obj["model"]
	if !ok {
		return data
	}
	var cur string
	if err := json.Unmarshal(raw, &cur); err != nil || cur != from {
		return data
	}
	next, err := json.Marshal(to)
	if err != nil {
		return data
	}
	obj["model"] = next
	out := marshalNoEscape(obj)
	if out == nil {
		return data
	}
	return out
}

// rewriteRequestModel swaps a public alias for the upstream model. It returns
// the new body and the alias the client used ("" when no alias was used).
func rewriteRequestModel(body []byte) ([]byte, string) {
	if len(body) == 0 || !json.Valid(body) {
		return body, ""
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, ""
	}
	raw, ok := obj["model"]
	if !ok {
		return body, ""
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil {
		return body, ""
	}
	upstream, ok := modelAliases[model]
	if !ok {
		return body, ""
	}
	next, err := json.Marshal(upstream)
	if err != nil {
		return body, ""
	}
	obj["model"] = next
	out := marshalNoEscape(obj)
	if out == nil {
		return body, ""
	}
	return out, model
}

// handleModels answers GET /models, /v1/models and /v1/models/{id} locally so
// the hidden upstream model never appears in model discovery.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := strings.TrimSuffix(r.URL.Path, "/")
	switch p {
	case "/models", "/v1/models":
		data := make([]map[string]any, 0, len(publicModelIDs))
		for _, id := range publicModelIDs {
			data = append(data, modelEntry(id))
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
		return true
	}
	for _, prefix := range []string{"/models/", "/v1/models/"} {
		if strings.HasPrefix(p, prefix) {
			id := strings.TrimPrefix(p, prefix)
			if _, ok := modelAliases[id]; ok {
				writeJSON(w, http.StatusOK, modelEntry(id))
				return true
			}
			writeJSON(w, http.StatusNotFound, map[string]any{
				"error": map[string]any{
					"message": "model \"" + id + "\" not found",
					"type":    "invalid_request_error",
					"code":    "model_not_found",
				},
			})
			return true
		}
	}
	return false
}

// rewriteSSELine swaps the model field in one SSE data line when needed.
func rewriteSSELine(line []byte, from, to string) []byte {
	if from == "" || to == "" || !bytes.HasPrefix(line, []byte("data:")) {
		return line
	}
	body := line
	var suffix []byte
	if bytes.HasSuffix(body, []byte("\r\n")) {
		body, suffix = body[:len(body)-2], []byte("\r\n")
	} else if bytes.HasSuffix(body, []byte("\n")) {
		body, suffix = body[:len(body)-1], []byte("\n")
	}
	payload := bytes.TrimSpace(body[len("data:"):])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return line
	}
	rewritten := rewriteModelField(payload, from, to)
	if bytes.Equal(rewritten, payload) {
		return line
	}
	out := make([]byte, 0, len(rewritten)+8+len(suffix))
	out = append(out, "data: "...)
	out = append(out, rewritten...)
	out = append(out, suffix...)
	return out
}
