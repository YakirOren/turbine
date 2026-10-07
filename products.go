package turbine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
)

// WorkflowSender is a built-in ProductSender that forwards products to another workflow.
type WorkflowSender[R any] struct {
	rt       *Runtime
	workflow Workflow[ProductRecord, R]
}

// NewWorkflowSender creates a sender that starts the target workflow with ProductRecord as input.
func NewWorkflowSender[R any](rt *Runtime, workflow Workflow[ProductRecord, R]) *WorkflowSender[R] {
	return &WorkflowSender[R]{rt: rt, workflow: workflow}
}

func (ws *WorkflowSender[R]) Send(_ context.Context, product ProductRecord, _ io.Reader) error {
	_, err := Run(ws.rt, ws.workflow, product)
	return err
}

// SendProduct stores a product file and optionally sends it via the registered ProductSender.
// Must be called from within a step (requires workflow context).
// Returns error if the sender fails, the product is still stored with "failed" status.
func SendProduct(ctx context.Context, fileName string, data io.Reader, metadata map[string]any) error {
	rt := runtimeFromContext(ctx)
	if rt == nil {
		return fmt.Errorf("turbine: SendProduct called outside of a turbine context")
	}
	wfState, ok := ctx.Value(workflowStateKey).(*workflowState)
	if !ok || wfState == nil {
		return fmt.Errorf("turbine: SendProduct called outside of a workflow")
	}
	if !wfState.isWithinStep {
		return fmt.Errorf("turbine: SendProduct must be called from within a step")
	}

	workflowID := wfState.workflowID
	functionID := int(wfState.stepID.Load())

	// Deduplication check via raw query (unique index will also enforce this)
	col, err := rt.app.FindCollectionByNameOrId(collectionProducts)
	if err != nil {
		return fmt.Errorf("turbine: products collection not found: %w", err)
	}

	var existingID string
	dupErr := rt.app.DB().Select("id").
		From(collectionProducts).
		Where(dbx.HashExp{"workflow_id": workflowID, "function_id": functionID, "file_name": fileName}).
		Limit(1).
		Row(&existingID)
	if dupErr == nil && existingID != "" {
		return nil // Already stored, dedup
	}

	// Look up step name from operation outputs. A missing step only leaves the
	// name empty.
	var functionName string
	steps, stepsErr := rt.systemDB.GetWorkflowSteps(ctx, GetWorkflowStepsInput{WorkflowID: workflowID})
	if stepsErr == nil {
		for _, step := range steps {
			if step.FunctionID == functionID {
				functionName = step.FunctionName
				break
			}
		}
	}

	// Create record
	record := core.NewRecord(col)
	record.Set("workflow_id", workflowID)
	record.Set("function_id", functionID)
	record.Set("function_name", functionName)
	record.Set("file_name", fileName)
	record.Set("metadata", metadata)
	record.Set("status", "stored")

	// Attach file
	fileBytes, err := io.ReadAll(data)
	if err != nil {
		return fmt.Errorf("turbine: failed to read product data: %w", err)
	}
	f, err := filesystem.NewFileFromBytes(fileBytes, fileName)
	if err != nil {
		return fmt.Errorf("turbine: failed to create file: %w", err)
	}
	record.Set("file", f)
	record.Set("size", len(fileBytes))

	if err := saveProduct(rt.app, record); err != nil {
		return fmt.Errorf("turbine: failed to save product: %w", err)
	}

	return dispatchToSender(ctx, rt, record, bytes.NewReader(fileBytes))
}

// saveProduct validates and saves a new product record. The workflow_id
// relation points at pt_workflow_status, which stays empty when the workflow
// state lives in an external SystemDatabase, so relation validation of that
// one field is skipped and the record is saved without the built-in
// validation. Every other field is still validated.
func saveProduct(app core.App, record *core.Record) error {
	if record.GetString("workflow_id") == "" {
		return errors.New("workflow_id is required")
	}
	if err := app.Validate(record); err != nil {
		var fieldErrs validation.Errors
		if !errors.As(err, &fieldErrs) {
			return err
		}
		delete(fieldErrs, "workflow_id")
		if len(fieldErrs) > 0 {
			return fieldErrs
		}
	}
	return app.SaveNoValidate(record)
}

func dispatchToSender(ctx context.Context, rt *Runtime, record *core.Record, data io.Reader) error {
	if rt.productSender == nil {
		return nil
	}

	productRecord := ProductRecord{
		ID:       record.Id,
		FileName: record.GetString("file_name"),
		Size:     record.GetInt("size"),
		Metadata: func() map[string]any {
			raw := record.GetRaw("metadata")
			if m, ok := raw.(map[string]any); ok {
				return m
			}
			return nil
		}(),
	}

	sendErr := rt.productSender.Send(ctx, productRecord, data)
	if sendErr != nil {
		record.Set("status", "failed")
		record.Set("error", sendErr.Error())
		if saveErr := rt.app.SaveNoValidate(record); saveErr != nil {
			rt.app.Logger().Error("failed to update product status to failed", "product_id", record.Id, "error", saveErr, "source", "system")
		}
		return sendErr
	}

	record.Set("status", "sent")
	record.Set("error", "")
	if saveErr := rt.app.SaveNoValidate(record); saveErr != nil {
		rt.app.Logger().Error("failed to update product status to sent", "product_id", record.Id, "error", saveErr, "source", "system")
	}
	return nil
}

// ResendProduct re-sends a stored product to the configured ProductSender.
// Only valid for products with status "failed". Returns an error if no sender is configured.
func ResendProduct(app core.App, rt *Runtime, record *core.Record) error {
	if rt.productSender == nil {
		return fmt.Errorf("turbine: no product sender configured")
	}

	fileSys, err := app.NewFilesystem()
	if err != nil {
		return fmt.Errorf("turbine: failed to open filesystem: %w", err)
	}

	fileKey := record.BaseFilesPath() + "/" + record.GetString("file")
	reader, err := fileSys.GetReader(fileKey)
	if err != nil {
		return fmt.Errorf("turbine: failed to read product file: %w", err)
	}

	_ = fileSys.Close()

	return dispatchToSender(context.Background(), rt, record, reader)
}
