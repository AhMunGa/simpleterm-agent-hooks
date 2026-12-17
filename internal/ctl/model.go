package ctl

import (
	"context"
	"net/url"
	"time"
)

// modelOps are the operations of the model commands. They are not in required: a service
// without them still does everything else, and probe leaves "model" out of its caps.
var modelOps = map[string][2]string{
	"model.list":          {"get", "/api/model"},
	"session.switchModel": {"post", "/api/session/{sessionID}/model"},
}

// Bounds of the model list's answer.
const (
	maxModels       = 1000
	maxModelName    = 200 // characters
	maxModelID      = 256 // bytes, an id and a provider
	maxVariants     = 32
	maxVariant      = 64 // bytes
	maxModelStatus  = 32
	modelListSettle = 2 * time.Second
)

// modelPoll is the pause before a location's model list is asked again.
var modelPoll = 150 * time.Millisecond

// model is a model the session may use, as the app gets it: these five fields and nothing else.
type model struct {
	ID       string   `json:"id"`
	Provider string   `json:"provider"`
	Name     string   `json:"name"`
	Variants []string `json:"variants"`
	Status   string   `json:"status"`
}

// modelRef is a session's model (Model.Ref).
type modelRef struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Variant  string `json:"variant,omitempty"`
}

// rawModel is the part of the service's Model.Info that ctl reads. The rest of it (settings with
// an API key and a base URL, headers, body, cost, package) is never decoded, so it cannot reach
// an answer, standard error or a log.
type rawModel struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Name       string `json:"name"`
	Variants   []struct {
		ID string `json:"id"`
	} `json:"variants"`
	Status  string `json:"status"`
	Enabled bool   `json:"enabled"`
}

func (m rawModel) model() (model, bool) {
	if !m.Enabled || !plain(m.ID, maxModelID) || !plain(m.ProviderID, maxModelID) {
		return model{}, false
	}
	out := model{ID: m.ID, Provider: m.ProviderID, Name: cutRunes(m.Name, maxModelName), Variants: []string{}}
	for _, v := range m.Variants {
		if len(out.Variants) == maxVariants {
			break
		}
		if plain(v.ID, maxVariant) {
			out.Variants = append(out.Variants, v.ID)
		}
	}
	if plain(m.Status, maxModelStatus) {
		out.Status = m.Status
	}
	return out, true
}

func cutRunes(s string, n int) string {
	i := 0
	for k := range s {
		if i == n {
			return s[:k]
		}
		i++
	}
	return s
}

// modelsOK: the service's API document lists the model operations. A service without the
// document has no model commands either (probe leaves "model" out of caps for it).
func (s *service) modelsOK(ctx context.Context) result {
	doc, r := s.document(ctx)
	if r.code != ExitOK {
		return r
	}
	if doc == nil || !doc.lists(modelOps) {
		return unavailable(Schema)
	}
	return ok(nil)
}

// sessionModel is the session's model (nil: it has none yet) and its folder.
func (s *service) sessionModel(ctx context.Context, sid string) (*modelRef, string, result) {
	var got struct {
		Data struct {
			ID    string `json:"id"`
			Model *struct {
				ID         string `json:"id"`
				ProviderID string `json:"providerID"`
				Variant    string `json:"variant"`
			} `json:"model"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"data"`
	}
	if r := s.call(ctx, "GET", sessionPath(sid), nil, &got); r.code != ExitOK {
		return nil, "", r
	}
	if got.Data.ID != sid {
		return nil, "", unavailable(Schema)
	}
	m := got.Data.Model
	if m == nil || !plain(m.ID, maxModelID) || !plain(m.ProviderID, maxModelID) {
		return nil, got.Data.Location.Directory, ok(nil)
	}
	ref := &modelRef{ID: m.ID, Provider: m.ProviderID}
	if plain(m.Variant, maxVariant) {
		ref.Variant = m.Variant
	}
	return ref, got.Data.Location.Directory, ok(nil)
}

// models lists the models of a folder (the service's own folder when dir is empty). A folder
// the service has not loaded yet answers with no models at first and fills in within a fraction
// of a second [measured 2.4.5: 0, then 48, then 53 models, 60 ms apart], so an empty list is
// asked again until two answers agree, for 2 seconds at most.
func (s *service) models(ctx context.Context, dir string) ([]model, result) {
	path := "/api/model"
	if dir != "" {
		path += "?" + url.Values{"location[directory]": {dir}}.Encode()
	}
	end := time.Now().Add(modelListSettle)
	prev := -1
	var data []rawModel
	for {
		var got struct {
			Data []rawModel `json:"data"`
		}
		if r := s.call(ctx, "GET", path, nil, &got); r.code != ExitOK {
			return nil, r
		}
		if got.Data == nil {
			return nil, unavailable(Schema)
		}
		data = got.Data
		if (prev < 0 && len(data) > 0) || len(data) == prev || !time.Now().Add(modelPoll).Before(end) {
			break
		}
		prev = len(data)
		time.Sleep(modelPoll)
	}
	out := make([]model, 0, min(len(data), maxModels))
	for _, m := range data {
		if len(out) == maxModels {
			break
		}
		if mm, keep := m.model(); keep {
			out = append(out, mm)
		}
	}
	return out, ok(nil)
}

// modelList is the model-list answer.
func (s *service) modelList(ctx context.Context, sid string) result {
	if r := s.modelsOK(ctx); r.code != ExitOK {
		return r
	}
	cur, dir, r := s.sessionModel(ctx, sid)
	if r.code != ExitOK {
		return r
	}
	list, r := s.models(ctx, dir)
	if r.code != ExitOK {
		return r
	}
	f := map[string]any{"models": list}
	if cur != nil {
		f["current"] = cur
	}
	return ok(f)
}

// modelSet switches the session's model. The service takes any id it is given [measured 2.4.5:
// an unknown model or variant is 204 too], so the app offers only what model-list gave; without a
// variant the service sets its "default".
func (s *service) modelSet(ctx context.Context, req Request) result {
	if r := s.modelsOK(ctx); r.code != ExitOK {
		return r
	}
	ref := map[string]any{"id": req.Model, "providerID": req.Provider}
	if req.Variant != "" {
		ref["variant"] = req.Variant
	}
	return s.call(ctx, "POST", sessionPath(req.Sid, "model"), map[string]any{"model": ref}, nil)
}
