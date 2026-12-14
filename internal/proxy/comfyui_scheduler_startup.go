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
func newComfyUISchedulerProbe(backend config.Backend, comfyURL string, comfyHeaders http.Header,
	lease *config.ComfyUILeaseConfig, client *http.Client) (func(context.Context, string) bool, error) {
	scheduler, err := url.Parse(backend.URL)
	if err != nil {
		return nil, fmt.Errorf("parse ComfyUI scheduler URL: %w", err)
	}
	origin, err := url.Parse(comfyURL)
	if err != nil {
		return nil, fmt.Errorf("parse ComfyUI origin URL: %w", err)
	}
	runningURL := scheduler.JoinPath("running").String()
	modelsURL := scheduler.JoinPath("v1/models").String()
	queue := &comfyUIJobTracker{url: endpointURL(origin, "/queue").String(), headers: comfyHeaders, client: client}
	return func(ctx context.Context, requested string) bool {
		before := readySchedulerModel(ctx, client, runningURL, backend)
		if before == "" || (requested != "" && !schedulerModelMatches(ctx, client, modelsURL, backend, before, requested)) {
			return false
		}
		// Do not wait out a busy queue in this shortcut; the full verifier
		// owns that path.
		for i := 0; i < lease.StableQueueSamples(); i++ {
			if i != 0 && waitComfyUIReleasePoll(ctx, lease.PollIntervalDuration()) != nil {
				return false
			}
			busy, err := queue.queueBusy(ctx)
			if err != nil || busy {
				return false
			}
		}
		return readySchedulerModel(ctx, client, runningURL, backend) == before
	}, nil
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

func readySchedulerModel(ctx context.Context, client *http.Client, endpoint string, backend config.Backend) string {
	body := readSchedulerSnapshot(ctx, client, endpoint, backend)
	var snapshot struct {
		Running []struct {
			Model string `json:"model"`
			State string `json:"state"`
		} `json:"running"`
	}
	if json.Unmarshal(body, &snapshot) != nil || len(snapshot.Running) != 1 {
		return ""
	}
	model := snapshot.Running[0]
	if model.State != "ready" || model.Model == "" || strings.TrimSpace(model.Model) != model.Model || model.Model == comfyUISchedulerModel {
		return ""
	}
	return model.Model
}
