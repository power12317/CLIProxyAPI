package registry

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
	log "github.com/sirupsen/logrus"
)

// The optional build snapshot is refreshed by CI. Keep the release catalog
// separately so a later remote refresh can still recover its approved entries.
//
//go:embed models/codex_client_models*.json
var codexCatalogFiles embed.FS

const releaseCodexCatalogPath = "models/codex_client_models.json"

var embeddedCodexClientModelsJSON = func() []byte {
	data, err := codexCatalogFiles.ReadFile("models/codex_client_models.build.json")
	if err != nil {
		// The go:embed pattern always includes the checked-in release file.
		data, _ = codexCatalogFiles.ReadFile(releaseCodexCatalogPath)
	}
	return data
}()

func init() {
	if _, err := loadCodexClientModelsFromBytes(embeddedCodexClientModelsJSON, "embed"); err != nil {
		log.Warnf("registry: failed to parse embedded codex_client_models.json (Codex client catalog will remain unavailable until a valid remote refresh): %v", err)
	}
}

// GetCodexClientModelsJSON returns the current Codex client model catalog.
func GetCodexClientModelsJSON() []byte {
	data, _ := GetCodexClientModelsSnapshot()
	return data
}

// GetCodexClientModelsRevision returns the current revision of the Codex client model catalog.
func GetCodexClientModelsRevision() uint64 {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codexRevision
}

// GetCodexClientModelsSnapshot returns a consistent catalog copy and revision.
// The revision changes only when validated catalog content changes.
func GetCodexClientModelsSnapshot() ([]byte, uint64) {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return bytes.Clone(modelsCatalogStore.codexData), modelsCatalogStore.codexRevision
}

// CodexClientModelUsesResponsesLite reports whether the active template requests Responses Lite.
func CodexClientModelUsesResponsesLite(slug string) bool {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.UsesResponsesLite(slug)
}

// CodexClientModelServiceTiers reads the current client catalog without copying it.
func CodexClientModelServiceTiers(slug string) modelcatalog.CodexServiceTiers {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.ServiceTiers(slug)
}

// CodexClientModelThinkingLevels returns a copy of the template's supported reasoning levels.
func CodexClientModelThinkingLevels(slug string) []string {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.ThinkingLevels(slug)
}

type CodexPersistentTemplate = modelcatalog.CodexPersistentTemplate

// CodexClientPersistentTemplate returns the template from the current catalog.
// The selected route must independently advertise persistent mode.
func CodexClientPersistentTemplate(slug string) (CodexPersistentTemplate, bool) {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.PersistentTemplate(slug)
}

// loadCodexClientModelsFromBytes reports whether registered Codex models need refreshing.
func loadCodexClientModelsFromBytes(data []byte, source string) (bool, error) {
	data = restoreReleasedCodexModels(data)
	client, err := modelcatalog.ParseCodexClientModels(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}

	store := modelsCatalogStore
	store.mu.Lock()
	defer store.mu.Unlock()
	if bytes.Equal(store.codexData, data) {
		return false, nil
	}
	UpdateCodexResponsesLiteCapabilitiesFromCatalog(data)
	store.codexData = bytes.Clone(data)
	store.codex = client
	store.codexRevision++
	if store.data == nil {
		return false, nil
	}
	next := *store.data
	if !next.ApplyCodexEffortUpdates(client) {
		return false, nil
	}
	store.data = &next
	return true, nil
}

// Match complete, sorted JSON objects only. Any upstream field change wins.
var legacyCodexDigests = map[string]string{
	"gpt-5.5":       "c2352e085919b9fdd039ceb272f0bbd0463c8537b6a268bb15b14780d7f45249", // v8.0.79
	"gpt-5.6-sol":   "6b063290c12cca4d5a5d2bfb0400528074cc5cf7d610b252d010a1fbc8d7c849", // v8.1.20
	"gpt-5.6-terra": "886b61e5afb8bee7b085774dfe5baa918986255bdafacdc328ed94d40d82dea8", // v8.1.20
}

func restoreReleasedCodexModels(data []byte) []byte {
	var release []byte
	var doc *ojson.Doc
	for index, model := range ojson.GetBytesNoCopy(data, "models").Array() {
		slug := model.Get("slug").String()
		digest, ok := legacyCodexDigests[slug]
		if !ok || model.Get("visibility").String() != "list" {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(model.Raw))
		decoder.UseNumber()
		var fields map[string]any
		if err := decoder.Decode(&fields); err != nil {
			continue
		}
		canonical, err := json.Marshal(fields)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(canonical)) != digest {
			continue
		}
		if doc == nil {
			release, err = codexCatalogFiles.ReadFile(releaseCodexCatalogPath)
			if err != nil {
				return data
			}
			doc = ojson.NewDoc(data)
		}
		replacement := ojson.GetBytesNoCopy(release, `models.#(slug=="`+slug+`")`)
		if !replacement.IsObject() {
			continue
		}
		if err := doc.SetRaw("models."+strconv.Itoa(index), replacement.Raw); err != nil {
			return data
		}
	}
	if doc != nil {
		return doc.Bytes()
	}
	return data
}

// ValidateCodexClientModelsJSON validates the fields required to serve a
// complete Codex client model catalog.
// ValidateCodexClientModelsJSON checks a candidate before the fetcher selects its source.
func ValidateCodexClientModelsJSON(data []byte) error {
	_, err := modelcatalog.ParseCodexClientModels(data)
	return err
}
