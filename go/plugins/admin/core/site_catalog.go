package core

// 站点模型目录与批量抓取端点（1:1 对照 .NET OpenAiSiteCatalogClient + SiteCatalogApiController）：
//   GET  /api/admin/site-catalog/fetch-models/{siteId}
//   POST /api/admin/site-catalog/fetch-all-models
//   GET  /api/admin/site-catalog/fetch-all-progress/{taskId}
//   POST /api/admin/site-catalog/import-selected

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
)

const (
	maxConcurrentSiteFetches = 4
	defaultCatalogTaskLimit  = 16
	defaultCatalogTimeout    = 30 * time.Second
)

// RemoteModelInfo 从站点抓取到的单个远端模型及当前导入状态。
type RemoteModelInfo struct {
	RemoteModelName     string  `json:"remoteModelName"`
	ExistingMappingID   *string `json:"existingMappingId"`
	IsEnabled           bool    `json:"isEnabled"`
	ExistingDisplayName *string `json:"existingDisplayName"`
}

// SiteFetchResult 批量抓取中单个站点的进度与结果。
type SiteFetchResult struct {
	SiteID   string            `json:"siteId"`
	SiteName string            `json:"siteName"`
	Status   string            `json:"status"` // pending / running / success / fail
	Error    *string           `json:"error"`
	Models   []RemoteModelInfo `json:"models"`
}

// FetchAllProgress 批量抓取总进度快照。
type FetchAllProgress struct {
	TaskID         string            `json:"taskId"`
	TotalSites     int               `json:"totalSites"`
	CompletedSites int               `json:"completedSites"`
	IsCompleted    bool              `json:"isCompleted"`
	Sites          []SiteFetchResult `json:"sites"`
	CreatedAt      time.Time         `json:"createdAt"`
	CompletedAt    *time.Time        `json:"completedAt"`
}

type modelSelectionItem struct {
	SiteID          string `json:"siteId"`
	RemoteModelName string `json:"remoteModelName"`
	DisplayName     string `json:"displayName"`
	Selected        bool   `json:"selected"`
}

type importSelectedRequest struct {
	Selections []modelSelectionItem `json:"selections"`
}

type siteCatalogStore struct {
	mu          sync.Mutex
	tasks       map[string]*FetchAllProgress
	activeCount int
	limit       int
	client      *http.Client
}

func (p *Plugin) catalog() *siteCatalogStore {
	p.catalogOnce.Do(func() {
		limit := p.d.CatalogTaskLimit
		if limit <= 0 {
			limit = defaultCatalogTaskLimit
		}
		p.catalogStore = &siteCatalogStore{
			tasks:  map[string]*FetchAllProgress{},
			limit:  limit,
			client: &http.Client{Timeout: defaultCatalogTimeout},
		}
	})
	return p.catalogStore
}

func (p *Plugin) mountSiteCatalog(r chi.Router) {
	r.Get("/fetch-models/{siteId}", p.catalogFetchModels)
	r.Post("/fetch-all-models", p.catalogFetchAllModels)
	r.Get("/fetch-all-progress/{taskId}", p.catalogGetFetchAllProgress)
	r.Post("/import-selected", p.catalogImportSelected)
}

func (p *Plugin) catalogFetchModels(w http.ResponseWriter, r *http.Request) {
	rawSiteID := chi.URLParam(r, "siteId")
	siteID, ok := mvcbind.ParseGuid(rawSiteID)
	if !ok {
		errs := mvcbind.NewErrors()
		errs.Add("siteId", mvcbind.InvalidValueMessage(rawSiteID))
		mvcbind.WriteValidation(w, errs)
		return
	}
	site, err := loadSiteRow(r.Context(), p.d.Reader, siteID)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if site == nil {
		writeBareJSON(w, http.StatusNotFound, map[string]any{"message": "站点不存在"})
		return
	}
	remoteModels, err := p.fetchRemoteSiteModels(r.Context(), site)
	if err != nil {
		// 对齐 .NET：上游请求失败时仍返回 HTTP 200 + { success: false, message }
		writeBareJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	items, err := p.correlateRemoteModels(r.Context(), site.Id, remoteModels)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	writeBareJSON(w, http.StatusOK, items)
}

func (p *Plugin) catalogFetchAllModels(w http.ResponseWriter, r *http.Request) {
	store := p.catalog()
	store.purgeExpired()

	rows, err := p.d.Reader.QueryContext(r.Context(), `
		SELECT Id, Name, BaseUrl, EndpointPathMode, ApiKey, EgressProxyUrl
		FROM Sites
		WHERE IsEnabled = 1 AND (ManagedSource IS NULL OR ManagedSource = '')
		ORDER BY Name ASC`)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	defer rows.Close()

	var sites []*domain.Site
	for rows.Next() {
		var s domain.Site
		var proxyURL sql.NullString
		if err := rows.Scan(&s.Id, &s.Name, &s.BaseUrl, &s.EndpointPathMode, &s.ApiKey, &proxyURL); err != nil {
			mvcbind.WriteInternalError(w)
			return
		}
		if proxyURL.Valid {
			s.EgressProxyUrl = &proxyURL.String
		}
		sites = append(sites, &s)
	}
	if err := rows.Err(); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if len(sites) == 0 {
		writeBareJSON(w, http.StatusOK, map[string]any{"taskId": "", "message": "没有启用的站点"})
		return
	}

	taskID := shortTaskID()
	progress := &FetchAllProgress{
		TaskID:     taskID,
		TotalSites: len(sites),
		Sites:      make([]SiteFetchResult, 0, len(sites)),
		CreatedAt:  time.Now().UTC(),
	}
	for _, s := range sites {
		progress.Sites = append(progress.Sites, SiteFetchResult{
			SiteID:   s.Id,
			SiteName: s.Name,
			Status:   "pending",
			Models:   []RemoteModelInfo{},
		})
	}

	store.mu.Lock()
	if store.activeCount >= store.limit {
		store.mu.Unlock()
		writeBareJSON(w, http.StatusTooManyRequests, map[string]any{"message": "后台模型抓取任务较多，请稍后重试"})
		return
	}
	store.activeCount++
	store.tasks[taskID] = progress
	store.mu.Unlock()

	go p.runFetchAllTask(store, taskID, sites)
	writeBareJSON(w, http.StatusOK, map[string]any{"taskId": taskID})
}

func (p *Plugin) catalogGetFetchAllProgress(w http.ResponseWriter, r *http.Request) {
	store := p.catalog()
	store.purgeExpired()
	taskID := chi.URLParam(r, "taskId")

	store.mu.Lock()
	progress, ok := store.tasks[taskID]
	if !ok {
		store.mu.Unlock()
		writeBareJSON(w, http.StatusNotFound, map[string]any{"message": "任务不存在"})
		return
	}
	snap := cloneProgress(progress)
	store.mu.Unlock()

	writeBareJSON(w, http.StatusOK, snap)
}

func (p *Plugin) catalogImportSelected(w http.ResponseWriter, r *http.Request) {
	var req importSelectedRequest
	if !mvcbind.ReadBody(w, r, &req, mvcbind.BodySpec{}) {
		return
	}
	if len(req.Selections) == 0 {
		writeBareJSON(w, http.StatusBadRequest, map[string]any{"message": "未收到任何模型选择数据"})
		return
	}
	hasSelected := false
	for _, sel := range req.Selections {
		if sel.Selected {
			hasSelected = true
			break
		}
	}
	if !hasSelected {
		writeBareJSON(w, http.StatusBadRequest, map[string]any{"message": "请至少选择一个模型"})
		return
	}

	ctx := r.Context()
	// 收集去重后的 siteId（按原值及解析后小写 GUID 规范化）
	siteOrder := make([]string, 0)
	bySite := map[string][]modelSelectionItem{}
	publicNamesMap := map[string]struct{}{}
	for i := range req.Selections {
		item := req.Selections[i]
		sid, ok := mvcbind.ParseGuid(item.SiteID)
		if !ok {
			errs := mvcbind.NewErrors()
			errs.Add(fmt.Sprintf("selections[%d].siteId", i), mvcbind.InvalidValueMessage(item.SiteID))
			mvcbind.WriteValidation(w, errs)
			return
		}
		item.SiteID = sid
		if _, exists := bySite[sid]; !exists {
			siteOrder = append(siteOrder, sid)
		}
		bySite[sid] = append(bySite[sid], item)
		if item.Selected {
			pub := strings.TrimSpace(item.DisplayName)
			if pub == "" {
				pub = item.RemoteModelName
			}
			publicNamesMap[pub] = struct{}{}
		}
	}

	tx, err := p.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	existingModels, err := loadModelLibraryByNameTx(ctx, tx, publicNamesMap)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}

	importedCount := 0
	nowText := domain.FormatDbTime(time.Now().UTC())
	for _, siteID := range siteOrder {
		canonicalSiteID := siteID
		var dbSiteID string
		if err := tx.QueryRowContext(ctx, `SELECT Id FROM Sites WHERE Id = ? COLLATE NOCASE`, siteID).Scan(&dbSiteID); err == nil && dbSiteID != "" {
			canonicalSiteID = dbSiteID
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			mvcbind.WriteInternalError(w)
			return
		}
		existingMappings, err := loadSiteMappingsTx(ctx, tx, canonicalSiteID)
		if err != nil {
			mvcbind.WriteInternalError(w)
			return
		}
		for _, item := range bySite[siteID] {
			publicName := strings.TrimSpace(item.DisplayName)
			if publicName == "" {
				publicName = item.RemoteModelName
			}
			var existing *catalogMappingRow
			for i := range existingMappings {
				if existingMappings[i].RemoteModelName == item.RemoteModelName {
					existing = &existingMappings[i]
					break
				}
			}
			if item.Selected {
				modelID, ok := existingModels[publicName]
				if !ok {
					modelID = newGUID()
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
						VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`,
						modelID, publicName, publicName, nowText); err != nil {
						mvcbind.WriteInternalError(w)
						return
					}
					existingModels[publicName] = modelID
				}
				if existing == nil {
					newMapID := newGUID()
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
						VALUES (?, ?, ?, ?, 'imported', 0, 1, 'None')`,
						newMapID, canonicalSiteID, modelID, item.RemoteModelName); err != nil {
						mvcbind.WriteInternalError(w)
						return
					}
					existingMappings = append(existingMappings, catalogMappingRow{
						ID:                 newMapID,
						SiteID:             canonicalSiteID,
						ModelLibraryItemID: modelID,
						RemoteModelName:    item.RemoteModelName,
						IsEnabled:          true,
					})
				} else {
					if _, err := tx.ExecContext(ctx, `
						UPDATE SiteModelMappings SET ModelLibraryItemId = ?, IsEnabled = 1, LastStatus = 'updated' WHERE Id = ? COLLATE NOCASE`,
						modelID, existing.ID); err != nil {
						mvcbind.WriteInternalError(w)
						return
					}
					existing.ModelLibraryItemID = modelID
					existing.IsEnabled = true
				}
				importedCount++
			} else if existing != nil {
				if _, err := tx.ExecContext(ctx, `
					UPDATE SiteModelMappings SET IsEnabled = 0, LastStatus = 'disabled' WHERE Id = ? COLLATE NOCASE`,
					existing.ID); err != nil {
					mvcbind.WriteInternalError(w)
					return
				}
				existing.IsEnabled = false
			}
		}
	}

	if err := tx.Commit(); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	committed = true

	p.changed()
	writeBareJSON(w, http.StatusOK, map[string]any{"importedCount": importedCount})
}

// BootstrapSiteModels 自动拉取普通站点的远端模型清单并导入缺失的模型映射（幂等，不覆盖已有启用映射）。
func (p *Plugin) BootstrapSiteModels(ctx context.Context, siteID string) (int, error) {
	site, err := loadSiteRow(ctx, p.d.Reader, siteID)
	if err != nil {
		return 0, err
	}
	if site == nil || !site.IsEnabled {
		return 0, nil
	}
	remoteModels, err := p.fetchRemoteSiteModels(ctx, site)
	if err != nil {
		return 0, err
	}
	if len(remoteModels) == 0 {
		return 0, nil
	}

	// 去重保序
	seen := map[string]bool{}
	models := make([]string, 0, len(remoteModels))
	publicNamesMap := map[string]struct{}{}
	for _, m := range remoteModels {
		name := strings.TrimSpace(m)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		models = append(models, name)
		publicNamesMap[name] = struct{}{}
	}
	if len(models) == 0 {
		return 0, nil
	}

	tx, err := p.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	existingModels, err := loadModelLibraryByNameTx(ctx, tx, publicNamesMap)
	if err != nil {
		return 0, err
	}
	existingMappings, err := loadSiteMappingsTx(ctx, tx, site.Id)
	if err != nil {
		return 0, err
	}
	existingByName := make(map[string]catalogMappingRow, len(existingMappings))
	for _, em := range existingMappings {
		existingByName[em.RemoteModelName] = em
	}

	importedCount := 0
	nowText := domain.FormatDbTime(time.Now().UTC())
	for _, remoteName := range models {
		modelID, ok := existingModels[remoteName]
		if !ok {
			modelID = newGUID()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
				VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`,
				modelID, remoteName, remoteName, nowText); err != nil {
				return 0, err
			}
			existingModels[remoteName] = modelID
		}
		if ex, exists := existingByName[remoteName]; !exists {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
				VALUES (?, ?, ?, ?, 'imported', 0, 1, 'None')`,
				newGUID(), site.Id, modelID, remoteName); err != nil {
				return 0, err
			}
			importedCount++
		} else if !ex.IsEnabled {
			if _, err := tx.ExecContext(ctx, `
				UPDATE SiteModelMappings SET ModelLibraryItemId = ?, IsEnabled = 1, LastStatus = 'imported' WHERE Id = ? COLLATE NOCASE`,
				modelID, ex.ID); err != nil {
				return 0, err
			}
			importedCount++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	if importedCount > 0 {
		p.changed()
	}
	return importedCount, nil
}

func (p *Plugin) runFetchAllTask(store *siteCatalogStore, taskID string, sites []*domain.Site) {
	defer func() {
		store.mu.Lock()
		if store.activeCount > 0 {
			store.activeCount--
		}
		if cur, ok := store.tasks[taskID]; ok {
			cur.IsCompleted = true
			completed := 0
			for _, s := range cur.Sites {
				if s.Status == "success" || s.Status == "fail" {
					completed++
				}
			}
			cur.CompletedSites = completed
			now := time.Now().UTC()
			cur.CompletedAt = &now
		}
		store.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	for batchStart := 0; batchStart < len(sites); batchStart += maxConcurrentSiteFetches {
		end := batchStart + maxConcurrentSiteFetches
		if end > len(sites) {
			end = len(sites)
		}
		var wg sync.WaitGroup
		for idx := batchStart; idx < end; idx++ {
			wg.Add(1)
			go func(siteIdx int, s *domain.Site) {
				defer wg.Done()
				p.fetchSingleSiteModels(ctx, store, taskID, siteIdx, s)
			}(idx, sites[idx])
		}
		wg.Wait()
	}
}

func (p *Plugin) fetchSingleSiteModels(ctx context.Context, store *siteCatalogStore, taskID string, siteIdx int, site *domain.Site) {
	store.mu.Lock()
	progress, ok := store.tasks[taskID]
	if !ok {
		store.mu.Unlock()
		return
	}
	progress.Sites[siteIdx].Status = "running"
	store.mu.Unlock()

	remoteModels, err := p.fetchRemoteSiteModels(ctx, site)
	var correlated []RemoteModelInfo
	if err == nil {
		correlated, err = p.correlateRemoteModels(ctx, site.Id, remoteModels)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if cur, ok := store.tasks[taskID]; ok {
		if err != nil {
			msg := err.Error()
			cur.Sites[siteIdx].Status = "fail"
			cur.Sites[siteIdx].Error = &msg
		} else {
			cur.Sites[siteIdx].Status = "success"
			cur.Sites[siteIdx].Models = correlated
		}
		completed := 0
		for _, s := range cur.Sites {
			if s.Status == "success" || s.Status == "fail" {
				completed++
			}
		}
		cur.CompletedSites = completed
	}
}

func (p *Plugin) fetchRemoteSiteModels(ctx context.Context, site *domain.Site) ([]string, error) {
	apiKey, keyProxy := p.resolveActiveCredential(ctx, site.Id, site.ApiKey)
	egressProxy := ""
	if keyProxy != nil && strings.TrimSpace(*keyProxy) != "" {
		egressProxy = strings.TrimSpace(*keyProxy)
	} else if site.EgressProxyUrl != nil && strings.TrimSpace(*site.EgressProxyUrl) != "" {
		egressProxy = strings.TrimSpace(*site.EgressProxyUrl)
	}

	client := p.catalog().client
	var release func()
	if p.d.CatalogHTTP != nil {
		c, rel, err := p.d.CatalogHTTP(ctx, egressProxy)
		if err != nil {
			return nil, err
		}
		if c != nil {
			client = c
		}
		release = rel
	} else if egressProxy != "" {
		return nil, errors.New("Network policy resolver is unavailable.")
	}
	if release != nil {
		defer release()
	}

	targetURL := buildCatalogModelsURL(site.BaseUrl, site.EndpointPathMode)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("Response status code does not indicate success: %d (%s).", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		if item.ID != "" {
			out = append(out, item.ID)
		}
	}
	return out, nil
}

func (p *Plugin) resolveActiveCredential(ctx context.Context, siteID, fallbackKey string) (string, *string) {
	var keyVal sql.NullString
	var proxyURL sql.NullString
	err := p.d.Reader.QueryRowContext(ctx, `
		SELECT KeyValue, EgressProxyUrl
		FROM SiteKeys
		WHERE SiteId = ? COLLATE NOCASE AND IsEnabled = 1
		ORDER BY Priority ASC, CreatedAt ASC
		LIMIT 1`, siteID).Scan(&keyVal, &proxyURL)
	if err != nil {
		return fallbackKey, nil
	}
	k := fallbackKey
	if keyVal.Valid && keyVal.String != "" {
		k = keyVal.String
	}
	var proxy *string
	if proxyURL.Valid {
		proxy = &proxyURL.String
	}
	return k, proxy
}

func (p *Plugin) correlateRemoteModels(ctx context.Context, siteID string, remoteModels []string) ([]RemoteModelInfo, error) {
	mappings, err := loadSiteMappings(ctx, p.d.Reader, siteID)
	if err != nil {
		return nil, err
	}
	namesMap := map[string]struct{}{}
	for _, name := range remoteModels {
		namesMap[name] = struct{}{}
	}
	idsMap := map[string]struct{}{}
	for _, m := range mappings {
		if m.ModelLibraryItemID != "" && m.ModelLibraryItemID != "00000000-0000-0000-0000-000000000000" {
			idsMap[strings.ToLower(m.ModelLibraryItemID)] = struct{}{}
		}
	}
	modelByID, modelByName, err := loadCorrelatedModelItems(ctx, p.d.Reader, namesMap, idsMap)
	if err != nil {
		return nil, err
	}

	result := make([]RemoteModelInfo, 0, len(remoteModels))
	for _, remoteName := range remoteModels {
		var mapping *catalogMappingRow
		for i := range mappings {
			if mappings[i].RemoteModelName == remoteName {
				mapping = &mappings[i]
				break
			}
		}
		var modelItemName string
		var foundItem bool
		if mapping != nil {
			modelItemName, foundItem = modelByID[strings.ToLower(mapping.ModelLibraryItemID)]
		} else {
			modelItemName, foundItem = modelByName[remoteName]
		}
		hasValidImport := mapping != nil && foundItem

		var existingMappingID *string
		if hasValidImport {
			idCopy := mapping.ID
			existingMappingID = &idCopy
		}
		var existingDisplayName *string
		if foundItem && modelItemName != remoteName {
			nameCopy := modelItemName
			existingDisplayName = &nameCopy
		}
		result = append(result, RemoteModelInfo{
			RemoteModelName:     remoteName,
			ExistingMappingID:   existingMappingID,
			IsEnabled:           hasValidImport && mapping.IsEnabled,
			ExistingDisplayName: existingDisplayName,
		})
	}
	return result, nil
}

type catalogMappingRow struct {
	ID                 string
	SiteID             string
	ModelLibraryItemID string
	RemoteModelName    string
	IsEnabled          bool
}

type queryContexter interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadSiteRow(ctx context.Context, reader *sql.DB, siteID string) (*domain.Site, error) {
	var s domain.Site
	var proxyURL sql.NullString
	err := reader.QueryRowContext(ctx, `
		SELECT Id, Name, BaseUrl, EndpointPathMode, ApiKey, EgressProxyUrl
		FROM Sites
		WHERE Id = ? COLLATE NOCASE`, siteID).Scan(&s.Id, &s.Name, &s.BaseUrl, &s.EndpointPathMode, &s.ApiKey, &proxyURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if proxyURL.Valid {
		s.EgressProxyUrl = &proxyURL.String
	}
	return &s, nil
}

func loadSiteMappings(ctx context.Context, q queryContexter, siteID string) ([]catalogMappingRow, error) {
	return loadSiteMappingsTx(ctx, q, siteID)
}

func loadSiteMappingsTx(ctx context.Context, q queryContexter, siteID string) ([]catalogMappingRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT Id, SiteId, ModelLibraryItemId, RemoteModelName, IsEnabled
		FROM SiteModelMappings
		WHERE SiteId = ? COLLATE NOCASE`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalogMappingRow
	for rows.Next() {
		var r catalogMappingRow
		var enabled int
		if err := rows.Scan(&r.ID, &r.SiteID, &r.ModelLibraryItemID, &r.RemoteModelName, &enabled); err != nil {
			return nil, err
		}
		r.IsEnabled = enabled == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadCorrelatedModelItems(ctx context.Context, reader *sql.DB, names, ids map[string]struct{}) (byID map[string]string, byName map[string]string, err error) {
	byID = map[string]string{}
	byName = map[string]string{}
	if len(names) == 0 && len(ids) == 0 {
		return byID, byName, nil
	}
	var clauses []string
	var args []any
	if len(names) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
		clauses = append(clauses, "ModelName IN ("+ph+")")
		for n := range names {
			args = append(args, n)
		}
	}
	if len(ids) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		clauses = append(clauses, "LOWER(Id) IN ("+ph+")")
		for id := range ids {
			args = append(args, strings.ToLower(id))
		}
	}
	rows, err := reader.QueryContext(ctx, `SELECT Id, ModelName FROM ModelLibraryItems WHERE `+strings.Join(clauses, " OR "), args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, nil, err
		}
		byID[strings.ToLower(id)] = name
		byName[name] = name
	}
	return byID, byName, rows.Err()
}

func loadModelLibraryByNameTx(ctx context.Context, tx *sql.Tx, names map[string]struct{}) (map[string]string, error) {
	out := map[string]string{}
	if len(names) == 0 {
		return out, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	args := make([]any, 0, len(names))
	for n := range names {
		args = append(args, n)
	}
	rows, err := tx.QueryContext(ctx, `SELECT Id, ModelName FROM ModelLibraryItems WHERE ModelName IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[name] = id
	}
	return out, rows.Err()
}

func buildCatalogModelsURL(baseURL, mode string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.EqualFold(strings.TrimSpace(mode), "versioned-base") {
		return trimmed + "/models"
	}
	return trimmed + "/v1/models"
}

func (s *siteCatalogStore) purgeExpired() {
	now := time.Now().UTC()
	completedCutoff := now.Add(-10 * time.Minute)
	staleCutoff := now.Add(-1 * time.Hour)

	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.tasks {
		var expired bool
		if p.IsCompleted {
			expired = p.CompletedAt != nil && !p.CompletedAt.After(completedCutoff)
		} else {
			expired = !p.CreatedAt.After(staleCutoff)
		}
		if expired {
			delete(s.tasks, id)
		}
	}
}

func cloneProgress(src *FetchAllProgress) FetchAllProgress {
	cp := FetchAllProgress{
		TaskID:         src.TaskID,
		TotalSites:     src.TotalSites,
		CompletedSites: src.CompletedSites,
		IsCompleted:    src.IsCompleted,
		CreatedAt:      src.CreatedAt,
		Sites:          make([]SiteFetchResult, 0, len(src.Sites)),
	}
	if src.CompletedAt != nil {
		t := *src.CompletedAt
		cp.CompletedAt = &t
	}
	for _, s := range src.Sites {
		sc := SiteFetchResult{
			SiteID:   s.SiteID,
			SiteName: s.SiteName,
			Status:   s.Status,
			Models:   make([]RemoteModelInfo, len(s.Models)),
		}
		if s.Error != nil {
			e := *s.Error
			sc.Error = &e
		}
		copy(sc.Models, s.Models)
		cp.Sites = append(cp.Sites, sc)
	}
	return cp
}

func shortTaskID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func writeBareJSON(w http.ResponseWriter, status int, v any) {
	mvcbind.WriteJSON(w, status, mvcbind.JSONContentType, v)
}
