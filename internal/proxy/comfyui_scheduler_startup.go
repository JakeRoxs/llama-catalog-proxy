package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/catalog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
)

const (
	comfyUISchedulerModel    = "comfyui_auto"
	maxSchedulerRunningBytes = 1 << 20
)

// The operator must ensure the one scheduler exclusively manages GPU workloads.
// Its /running response is a process snapshot, not a report of VRAM ownership.
type comfyUISchedulerProbe struct {
	backend    config.Backend
	client     *http.Client
	runningURL string
	modelsURL  string
	queue      *comfyUIJobTracker
	lease      *config.ComfyUILeaseConfig
}

func newComfyUISchedulerProbe(backend config.Backend, comfyURL string, comfyHeaders http.Header,
	lease *config.ComfyUILeaseConfig, client *http.Client) (*comfyUISchedulerProbe, error) {
	scheduler, err := url.Parse(backend.URL)
	if err != nil {
		return nil, fmt.Errorf("parse ComfyUI scheduler URL: %w", err)
	}
	origin, err := url.Parse(comfyURL)
	if err != nil {
		return nil, fmt.Errorf("parse ComfyUI origin URL: %w", err)
	}
	return &comfyUISchedulerProbe{
		backend: backend, client: client, lease: lease,
		runningURL: scheduler.JoinPath("running").String(),
		modelsURL:  scheduler.JoinPath("v1/models").String(),
		queue:      &comfyUIJobTracker{url: endpointURL(origin, "/queue").String(), headers: comfyHeaders, client: client},
	}, nil
}

func (p *comfyUISchedulerProbe) residentReady(ctx context.Context, requested string) bool {
	before, ok := p.runningModel(ctx)
	if !ok || before == "" || before == comfyUISchedulerModel {
		return false
	}
	if requested != "" && !schedulerModelMatches(ctx, p.client, p.modelsURL, p.backend, before, requested) {
		return false
	}
	return p.stableQueueAndScheduler(ctx, before, false)
}

// A swap to ComfyUI does not require proof that VRAM is free. The scheduler
// unloads its current model. Refused/DNS-not-found is acceptable only if the
// scheduler does not claim ComfyUI is already ready.
func (p *comfyUISchedulerProbe) handoffReady(ctx context.Context) bool {
	before, ok := p.runningModel(ctx)
	return ok && p.stableQueueAndScheduler(ctx, before, before != comfyUISchedulerModel)
}

func (p *comfyUISchedulerProbe) stableQueueAndScheduler(ctx context.Context, before string, allowUnavailable bool) bool {
	for i := 0; i < p.lease.StableQueueSamples(); i++ {
		if i != 0 && waitComfyUIReleasePoll(ctx, p.lease.PollIntervalDuration()) != nil {
			return false
		}
		busy, err := p.queue.queueBusy(ctx)
		if busy || (err != nil && (!allowUnavailable || !isComfyUIUnavailableBeforeFree(err))) {
			return false
		}
	}
	after, ok := p.runningModel(ctx)
	return ok && after == before
}

// Only current scheduler catalog evidence can map a requested filter alias to
// the resident model. A competing canonical ID or alias makes the match unsafe.
func schedulerModelMatches(ctx context.Context, client *http.Client, endpoint string, backend config.Backend, resident, requested string) bool {
	body := readSchedulerSnapshot(ctx, client, endpoint, backend)
	var snapshot struct {
		Data []map[string]any `json:"data"`
	}
	if json.Unmarshal(body, &snapshot) != nil {
		return false
	}
	matches := 0
	for _, row := range snapshot.Data {
		matched, conflict := schedulerCatalogRowMatch(row, resident, requested)
		if conflict {
			return false
		}
		if matched {
			matches++
		}
	}
	return matches == 1
}

func schedulerCatalogRowMatch(row map[string]any, resident, requested string) (matched, conflict bool) {
	id, _ := row["id"].(string)
	meta, _ := row["meta"].(map[string]any)
	llamaSwap, _ := meta["llamaswap"].(map[string]any)
	if id == requested {
		switch {
		case id == resident && llamaSwap["type"] == "model":
			return true, false
		case llamaSwap["type"] == "alias" && llamaSwap["modelID"] == resident:
			// Alias-list rows are optional; require corroboration from the canonical row.
			return false, false
		default:
			return false, true
		}
	}
	if llamaSwap["type"] != "model" || !slices.Contains(catalog.ModelAliases(map[string]any{"meta": meta}), requested) {
		return false, false
	}
	return id == resident, id != resident
}

func readSchedulerSnapshot(ctx context.Context, client *http.Client, endpoint string, backend config.Backend) []byte {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	applyBackendHeaders(request.Header, backend)
	response, err := client.Do(request)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxSchedulerRunningBytes+1))
	if err != nil || len(body) > maxSchedulerRunningBytes {
		return nil
	}
	return body
}

// The empty list means no managed process is running; missing, malformed or
// transitional process data is not evidence of an idle scheduler.
func (p *comfyUISchedulerProbe) runningModel(ctx context.Context) (string, bool) {
	body := readSchedulerSnapshot(ctx, p.client, p.runningURL, p.backend)
	var snapshot struct {
		Running []struct {
			Model string `json:"model"`
			State string `json:"state"`
		} `json:"running"`
	}
	if json.Unmarshal(body, &snapshot) != nil || snapshot.Running == nil || len(snapshot.Running) > 1 {
		return "", false
	}
	if len(snapshot.Running) == 0 {
		return "", true
	}
	model := snapshot.Running[0]
	if model.State != "ready" || model.Model == "" || strings.TrimSpace(model.Model) != model.Model {
		return "", false
	}
	return model.Model, true
}
