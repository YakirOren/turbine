package turbine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// This file holds the read/write entry points the dashboard uses on top of
// the SystemDatabase, so that no other package needs to touch execution state
// directly.

// QueryWorkflows returns a filtered, sorted and paginated page of workflows.
// See WorkflowQuery for the filter and pagination semantics.
func (rt *Runtime) QueryWorkflows(ctx context.Context, query WorkflowQuery) (WorkflowPage, error) {
	return rt.systemDB.QueryWorkflows(ctx, query)
}

// CountWorkflows returns workflow counts grouped by status and, optionally,
// by creation-time bucket. See CountWorkflowsInput.
func (rt *Runtime) CountWorkflows(ctx context.Context, input CountWorkflowsInput) ([]WorkflowCount, error) {
	return rt.systemDB.CountWorkflows(ctx, input)
}

// GetWorkflow returns a single workflow with its encoded input and output
// populated as *string (see SystemDatabase.QueryWorkflows). It returns an
// ErrWorkflowNotFound error when the workflow does not exist.
func (rt *Runtime) GetWorkflow(workflowID string) (Status, error) {
	page, err := rt.systemDB.QueryWorkflows(rt.ctx, WorkflowQuery{
		IDs:           []string{workflowID},
		Limit:         1,
		IncludeInput:  true,
		IncludeOutput: true,
	})
	if err != nil {
		return Status{}, err
	}
	if len(page.Items) == 0 {
		return Status{}, NewErrWorkflowNotFound(workflowID)
	}
	return page.Items[0], nil
}

// ListKV returns a page of entries of the global key-value store, including
// their IDs and schemas. See ListKVInput.
func (rt *Runtime) ListKV(ctx context.Context, input ListKVInput) (KVPage, error) {
	return rt.systemDB.ListKV(ctx, input)
}

// KVSetEntry creates or overwrites a key of the global store from an already
// encoded JSON value, optionally replacing its schema (see SetKVInput.Schema).
// The key must not be empty, the value must be present and valid JSON, and a
// non-empty schema must be valid JSON too.
func (rt *Runtime) KVSetEntry(ctx context.Context, input SetKVInput) error {
	if input.Key == "" {
		return errors.New("turbine: KV key must not be empty")
	}
	if input.Value == nil || *input.Value == "" || !json.Valid([]byte(*input.Value)) {
		return errors.New("turbine: KV value must be valid JSON")
	}
	if input.Schema != nil && *input.Schema != "" && !json.Valid([]byte(*input.Schema)) {
		return fmt.Errorf("turbine: KV schema must be valid JSON")
	}
	return rt.systemDB.SetKV(ctx, input)
}
