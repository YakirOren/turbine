package dashboard

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/YakirOren/turbine"
	"github.com/pocketbase/pocketbase/core"
)

// The endpoints in this file mimic the JSON that the PocketBase records API
// returns for the pt_workflow_status and pt_kv collections, so the dashboard
// UI can read them as if they were PocketBase collections while the data
// comes from the turbine SystemDatabase.

const (
	defaultPerPage = 30
	maxPerPage     = 500
)

const (
	collectionWorkflowStatus = "pt_workflow_status"
	collectionKV             = "pt_kv"
)

type listResponse struct {
	Page       int              `json:"page"`
	PerPage    int              `json:"perPage"`
	TotalItems int              `json:"totalItems"`
	TotalPages int              `json:"totalPages"`
	Items      []map[string]any `json:"items"`
}

func newListResponse(page, perPage, total int, items []map[string]any) listResponse {
	if items == nil {
		items = []map[string]any{}
	}
	return listResponse{
		Page:       page,
		PerPage:    perPage,
		TotalItems: total,
		TotalPages: int(math.Ceil(float64(total) / float64(perPage))),
		Items:      items,
	}
}

// parsePaging reads the page and perPage query params like PocketBase does.
func parsePaging(e *core.RequestEvent) (page, perPage int, err error) {
	q := e.Request.URL.Query()
	page, perPage = 1, defaultPerPage
	if v := q.Get("page"); v != "" {
		if page, err = strconv.Atoi(v); err != nil || page < 1 {
			return 0, 0, errors.New("page must be a positive integer")
		}
	}
	if v := q.Get("perPage"); v != "" {
		if perPage, err = strconv.Atoi(v); err != nil || perPage < 1 {
			return 0, 0, errors.New("perPage must be a positive integer")
		}
		perPage = min(perPage, maxPerPage)
	}
	return page, perPage, nil
}

func splitCSV(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// rawJSON decodes a stored encoded JSON value the way PocketBase emits JSON
// fields: parsed, null when empty. Non-JSON text is emitted as a string.
func rawJSON(encoded *string) any {
	if encoded == nil || *encoded == "" {
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(*encoded), &v); err != nil {
		return *encoded
	}
	return v
}

func workflowLookupError(e *core.RequestEvent, err error) error {
	if errors.Is(err, &turbine.Error{Code: turbine.ErrWorkflowNotFound}) {
		return e.NotFoundError("workflow not found", nil)
	}
	return e.InternalServerError("failed to load workflow", err)
}

func encodedString(v any) *string {
	if s, ok := v.(*string); ok {
		return s
	}
	return nil
}

// workflowRecord renders a Status with the column names of pt_workflow_status.
func workflowRecord(wf turbine.Status) map[string]any {
	errText := ""
	if wf.Error != nil {
		errText = wf.Error.Error()
	}
	tags := wf.Tags
	if tags == nil {
		tags = []string{}
	}
	var deadline int64
	if !wf.Deadline.IsZero() {
		deadline = wf.Deadline.UnixMilli()
	}
	return map[string]any{
		"id":                         wf.ID,
		"collectionName":             collectionWorkflowStatus,
		"status":                     string(wf.Status),
		"name":                       wf.Name,
		"inputs":                     rawJSON(encodedString(wf.Input)),
		"output":                     rawJSON(encodedString(wf.Output)),
		"error":                      errText,
		"executor_id":                wf.ExecutorID,
		"application_version":        wf.ApplicationVersion,
		"application_id":             wf.ApplicationID,
		"recovery_attempts":          wf.Attempts,
		"created_at_epoch_ms":        wf.CreatedAt.UnixMilli(),
		"updated_at_epoch_ms":        wf.UpdatedAt.UnixMilli(),
		"queue_name":                 wf.QueueName,
		"queue_partition_key":        wf.QueuePartitionKey,
		"deduplication_id":           wf.DeduplicationID,
		"priority":                   wf.Priority,
		"workflow_timeout_ms":        wf.Timeout.Milliseconds(),
		"workflow_deadline_epoch_ms": deadline,
		"owner_xid":                  wf.OwnerXID,
		"parent_function_id":         wf.ParentFunctionID,
		"app_status":                 wf.AppStatus,
		"app_status_color":           wf.AppStatusColor,
		"forked_from_workflow_id":    wf.ForkedFrom,
		"parent_workflow_id":         wf.ParentWorkflowID,
		"tags":                       tags,
		"summary":                    wf.Summary,
	}
}

var workflowSortFields = map[string]turbine.WorkflowSortField{
	"created_at_epoch_ms": turbine.WorkflowSortCreatedAt,
	"created_at":          turbine.WorkflowSortCreatedAt,
	"updated_at_epoch_ms": turbine.WorkflowSortUpdatedAt,
	"updated_at":          turbine.WorkflowSortUpdatedAt,
	"name":                turbine.WorkflowSortName,
	"status":              turbine.WorkflowSortStatus,
}

func parseEpochParam(e *core.RequestEvent, name string) (int64, error) {
	v := e.Request.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New(name + " must be a non-negative integer")
	}
	return n, nil
}

func (h *handlers) listWorkflows(e *core.RequestEvent) error {
	q := e.Request.URL.Query()

	page, perPage, err := parsePaging(e)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}

	query := turbine.WorkflowQuery{
		IDs:              splitCSV(q.Get("ids")),
		Names:            splitCSV(q.Get("name")),
		NameContains:     q.Get("q"),
		Tags:             splitCSV(q.Get("tag")),
		QueueName:        q.Get("queue"),
		ParentWorkflowID: q.Get("parent"),
		Offset:           (page - 1) * perPage,
		Limit:            perPage,
		IncludeInput:     q.Get("expand_input") == "1",
		IncludeOutput:    q.Get("expand_output") == "1",
	}
	for _, s := range splitCSV(q.Get("status")) {
		query.Statuses = append(query.Statuses, turbine.StatusType(s))
	}
	if query.CreatedFrom, err = parseEpochParam(e, "created_from"); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	if query.CreatedTo, err = parseEpochParam(e, "created_to"); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}

	if sort := q.Get("sort"); sort != "" {
		field := sort
		if strings.HasPrefix(field, "-") {
			query.SortDesc = true
		}
		field = strings.TrimLeft(field, "+-")
		sortField, ok := workflowSortFields[field]
		if !ok {
			return e.BadRequestError("unsupported sort field: "+field, nil)
		}
		query.SortField = sortField
	}

	result, err := h.rt.QueryWorkflows(e.Request.Context(), query)
	if err != nil {
		return e.InternalServerError("failed to query workflows", err)
	}

	items := make([]map[string]any, len(result.Items))
	for i, wf := range result.Items {
		items[i] = workflowRecord(wf)
	}
	return e.JSON(http.StatusOK, newListResponse(page, perPage, result.Total, items))
}

func (h *handlers) getWorkflow(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if id == "" {
		return e.BadRequestError("missing workflow id", nil)
	}
	wf, err := h.rt.GetWorkflow(id)
	if err != nil {
		return workflowLookupError(e, err)
	}
	return e.JSON(http.StatusOK, workflowRecord(wf))
}

// kvRecord renders a KVEntry with the fields of the pt_kv collection.
func kvRecord(entry turbine.KVEntry) map[string]any {
	return map[string]any{
		"id":                  entry.ID,
		"collectionName":      collectionKV,
		"key":                 entry.Key,
		"value":               rawJSON(entry.Value),
		"schema":              rawJSON(entry.Schema),
		"updated_at_epoch_ms": entry.UpdatedAt,
	}
}

func (h *handlers) listKV(e *core.RequestEvent) error {
	page, perPage, err := parsePaging(e)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	result, err := h.rt.ListKV(e.Request.Context(), turbine.ListKVInput{
		Prefix: e.Request.URL.Query().Get("q"),
		Offset: (page - 1) * perPage,
		Limit:  perPage,
	})
	if err != nil {
		return e.InternalServerError("failed to list kv", err)
	}
	items := make([]map[string]any, len(result.Items))
	for i, entry := range result.Items {
		items[i] = kvRecord(entry)
	}
	return e.JSON(http.StatusOK, newListResponse(page, perPage, result.Total, items))
}

// findKV returns the entry matching the filter, or false when there is none.
func (h *handlers) findKV(e *core.RequestEvent, filter turbine.ListKVInput) (turbine.KVEntry, bool, error) {
	filter.Limit = 1
	page, err := h.rt.ListKV(e.Request.Context(), filter)
	if err != nil || len(page.Items) == 0 {
		return turbine.KVEntry{}, false, err
	}
	return page.Items[0], true, nil
}

func (h *handlers) getKV(e *core.RequestEvent) error {
	entry, ok, err := h.findKV(e, turbine.ListKVInput{ID: e.Request.PathValue("id")})
	if err != nil {
		return e.InternalServerError("failed to load kv entry", err)
	}
	if !ok {
		return e.NotFoundError("kv entry not found", nil)
	}
	return e.JSON(http.StatusOK, kvRecord(entry))
}

// kvBody is the writable part of a pt_kv record. Absent and null are told
// apart, a PATCH leaves absent fields alone.
type kvBody map[string]json.RawMessage

func (b kvBody) has(field string) bool {
	_, ok := b[field]
	return ok
}

// isNull reports whether the field is absent or JSON null.
func (b kvBody) isNull(field string) bool {
	raw, ok := b[field]
	return !ok || string(raw) == "null"
}

// schemaInput converts the schema field to SetKVInput.Schema semantics.
func (b kvBody) schemaInput() *string {
	if !b.has("schema") {
		return nil
	}
	schema := ""
	if !b.isNull("schema") {
		schema = string(b["schema"])
	}
	return &schema
}

func (h *handlers) createKV(e *core.RequestEvent) error {
	var body kvBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid request body", nil)
	}
	var key string
	if raw, ok := body["key"]; ok {
		if err := json.Unmarshal(raw, &key); err != nil {
			return e.BadRequestError("key must be a string", nil)
		}
	}
	if key == "" {
		return e.BadRequestError("key is required", nil)
	}
	if body.isNull("value") {
		return e.BadRequestError("value is required", nil)
	}
	if _, exists, err := h.findKV(e, turbine.ListKVInput{Key: key}); err != nil {
		return e.InternalServerError("failed to create kv entry", err)
	} else if exists {
		return e.BadRequestError("key already exists", nil)
	}

	value := string(body["value"])
	if err := h.rt.KVSetEntry(e.Request.Context(), turbine.SetKVInput{Key: key, Value: &value, Schema: body.schemaInput()}); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	entry, ok, err := h.findKV(e, turbine.ListKVInput{Key: key})
	if err != nil || !ok {
		return e.InternalServerError("failed to load kv entry", err)
	}
	return e.JSON(http.StatusOK, kvRecord(entry))
}

func (h *handlers) updateKV(e *core.RequestEvent) error {
	entry, ok, err := h.findKV(e, turbine.ListKVInput{ID: e.Request.PathValue("id")})
	if err != nil {
		return e.InternalServerError("failed to load kv entry", err)
	}
	if !ok {
		return e.NotFoundError("kv entry not found", nil)
	}

	var body kvBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid request body", nil)
	}
	if raw, has := body["key"]; has {
		var key string
		if err := json.Unmarshal(raw, &key); err != nil || key != entry.Key {
			return e.BadRequestError("key cannot be changed", nil)
		}
	}

	input := turbine.SetKVInput{Key: entry.Key, Value: entry.Value, Schema: body.schemaInput()}
	if body.has("value") {
		if body.isNull("value") {
			return e.BadRequestError("value is required", nil)
		}
		value := string(body["value"])
		input.Value = &value
	}
	if err := h.rt.KVSetEntry(e.Request.Context(), input); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}

	updated, ok, err := h.findKV(e, turbine.ListKVInput{ID: entry.ID})
	if err != nil || !ok {
		return e.InternalServerError("failed to load kv entry", err)
	}
	return e.JSON(http.StatusOK, kvRecord(updated))
}

func (h *handlers) deleteKV(e *core.RequestEvent) error {
	entry, ok, err := h.findKV(e, turbine.ListKVInput{ID: e.Request.PathValue("id")})
	if err != nil {
		return e.InternalServerError("failed to load kv entry", err)
	}
	if !ok {
		return e.NotFoundError("kv entry not found", nil)
	}
	if err := h.rt.KVDelete(e.Request.Context(), entry.Key); err != nil {
		return e.InternalServerError("failed to delete kv entry", err)
	}
	return e.NoContent(http.StatusNoContent)
}
