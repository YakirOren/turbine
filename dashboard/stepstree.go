package dashboard

import (
	"net/http"
	"strconv"

	"github.com/YakirOren/turbine"
	"github.com/pocketbase/pocketbase/core"
)

type stepsTreeNode struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Type            string  `json:"type"`
	Status          string  `json:"status"`
	FunctionID      int     `json:"functionId"`
	StartedAtMs     int64   `json:"startedAtMs"`
	EndedAtMs       int64   `json:"endedAtMs"`
	Output          *string `json:"output"`
	Error           *string `json:"error"`
	ChildWorkflowID *string `json:"childWorkflowId"`
}

type stepsTreeEdge struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

type stepsTreeResponse struct {
	Nodes          []stepsTreeNode `json:"nodes"`
	Edges          []stepsTreeEdge `json:"edges"`
	WorkflowStatus string          `json:"workflowStatus"`
}

type stepRow struct {
	FunctionID      int
	FunctionName    string
	Output          *string
	Error           *string
	ChildWorkflowID *string
	StartedAtMs     int64
	EndedAtMs       int64
}

func (h *handlers) stepsTree(e *core.RequestEvent) error {
	workflowID := e.Request.PathValue("id")
	if workflowID == "" {
		return e.BadRequestError("missing workflow id", nil)
	}

	wf, err := h.rt.GetWorkflow(workflowID)
	if err != nil {
		return workflowLookupError(e, err)
	}
	workflowStatus := string(wf.Status)

	infos, err := h.rt.Steps(workflowID)
	if err != nil {
		return e.InternalServerError("failed to query workflow steps", err)
	}
	steps := make([]stepRow, len(infos))
	for i, info := range infos {
		steps[i] = stepRow{
			FunctionID:   info.FunctionID,
			FunctionName: info.FunctionName,
			Output:       &infos[i].Output,
			Error:        &infos[i].Error,
			StartedAtMs:  info.StartedAt,
			EndedAtMs:    info.EndedAt,
		}
		if info.ChildWorkflowID != "" {
			steps[i].ChildWorkflowID = &infos[i].ChildWorkflowID
		}
	}

	appStatus := wf.AppStatus
	nodes, edges := buildStepsTree(steps, workflowStatus, appStatus)

	return e.JSON(http.StatusOK, stepsTreeResponse{
		Nodes:          nodes,
		Edges:          edges,
		WorkflowStatus: workflowStatus,
	})
}

func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

func isBarrierStep(name string) bool {
	return name == "pt.sleep" || name == "pt.getResult"
}

func buildStepsTree(steps []stepRow, workflowStatus string, appStatus string) ([]stepsTreeNode, []stepsTreeEdge) {
	if len(steps) == 0 {
		return []stepsTreeNode{}, []stepsTreeEdge{}
	}

	nodes := make([]stepsTreeNode, 0, len(steps)+1)
	edges := make([]stepsTreeEdge, 0, len(steps))

	wfStatus := turbine.StatusType(workflowStatus)

	for _, s := range steps {
		nodeType := "step"
		if s.ChildWorkflowID != nil && *s.ChildWorkflowID != "" {
			nodeType = "child-workflow"
		}

		status := "success"
		switch {
		case s.Error != nil && *s.Error != "":
			status = "error"
		case s.EndedAtMs == 0 && wfStatus.IsTerminalFailure():
			// Step started but never wrote a result row. Workflow already in a
			// terminal failure state means the step was abandoned (panic, process
			// kill, shutdown cancel) and will never resume. Show as failed.
			status = "error"
		case s.EndedAtMs == 0:
			status = "running"
		}

		nodes = append(nodes, stepsTreeNode{
			ID:              strconv.Itoa(s.FunctionID),
			Name:            s.FunctionName,
			Type:            nodeType,
			Status:          status,
			FunctionID:      s.FunctionID,
			StartedAtMs:     s.StartedAtMs,
			EndedAtMs:       s.EndedAtMs,
			Output:          s.Output,
			Error:           s.Error,
			ChildWorkflowID: s.ChildWorkflowID,
		})
	}

	resultNodeID := "result"
	resultStatus := "success"
	switch {
	case wfStatus.IsTerminalFailure():
		resultStatus = "error"
	case wfStatus != turbine.StatusSuccess:
		resultStatus = "running"
	}
	nodes = append(nodes, stepsTreeNode{
		ID:     resultNodeID,
		Name:   workflowStatus,
		Type:   "workflow-result",
		Status: resultStatus,
	})

	// Track whether we need to inject a synthetic approval node
	approvalNodeID := ""
	if appStatus == turbine.AppStatusWaitingForApproval && !wfStatus.IsTerminal() {
		approvalNodeID = "approval-wait"
		nodes = append(nodes, stepsTreeNode{
			ID:     approvalNodeID,
			Name:   "Waiting for Approval",
			Type:   "approval",
			Status: "running",
		})
	}

	if len(steps) == 1 {
		if approvalNodeID != "" {
			edges = append(edges, stepsTreeEdge{Source: strconv.Itoa(steps[0].FunctionID), Target: approvalNodeID})
			edges = append(edges, stepsTreeEdge{Source: approvalNodeID, Target: resultNodeID})
		} else {
			edges = append(edges, stepsTreeEdge{Source: strconv.Itoa(steps[0].FunctionID), Target: resultNodeID})
		}
		return nodes, edges
	}

	// Detect parallel groups by checking if consecutive steps have overlapping
	// execution windows. Two steps overlap if the later one started before
	// the earlier one ended.
	type group struct {
		parentID string
		members  []string
		maxEnd   int64
	}

	var prevSequentialID string
	var lastSequentialID string
	var currentGroup *group

	for i, s := range steps {
		sid := strconv.Itoa(s.FunctionID)

		if i == 0 {
			lastSequentialID = sid
			continue
		}

		if isBarrierStep(s.FunctionName) {
			if currentGroup != nil {
				for _, memberID := range currentGroup.members {
					edges = append(edges, stepsTreeEdge{Source: memberID, Target: sid})
				}
				currentGroup = nil
			} else {
				edges = append(edges, stepsTreeEdge{Source: lastSequentialID, Target: sid})
			}
			prevSequentialID = lastSequentialID
			lastSequentialID = sid
			continue
		}

		// Check overlap with previous step (the one right before in function_id order)
		prev := steps[i-1]
		// Two steps are parallel if they started at approximately the same time
		// (within 50ms), which is the pattern for DoAsync calls
		const startToleranceMs int64 = 50
		isParallel := !isBarrierStep(prev.FunctionName) && abs(s.StartedAtMs-prev.StartedAtMs) <= startToleranceMs

		if isParallel {
			if currentGroup == nil {
				prevSid := strconv.Itoa(prev.FunctionID)

				if prevSequentialID == "" || prevSid == lastSequentialID && prevSequentialID == "" {
					// Previous step is the very first node, it becomes the parent
					currentGroup = &group{
						parentID: prevSid,
						members:  []string{sid},
						maxEnd:   s.EndedAtMs,
					}
					edges = append(edges, stepsTreeEdge{Source: prevSid, Target: sid})
				} else {
					// Previous step is a parallel sibling, rewire it into a group
					// The step before prev (prevSequentialID) becomes the parent
					parentID := prevSequentialID
					currentGroup = &group{
						parentID: parentID,
						members:  []string{prevSid, sid},
						maxEnd:   s.EndedAtMs,
					}
					if prev.EndedAtMs > currentGroup.maxEnd {
						currentGroup.maxEnd = prev.EndedAtMs
					}
					// Remove the sequential edge we already added for prev
					// and replace with parallel edges from parent
					edges = edges[:len(edges)-1]
					edges = append(edges,
						stepsTreeEdge{Source: parentID, Target: prevSid},
						stepsTreeEdge{Source: parentID, Target: sid},
					)
				}
			} else {
				currentGroup.members = append(currentGroup.members, sid)
				if s.EndedAtMs > currentGroup.maxEnd {
					currentGroup.maxEnd = s.EndedAtMs
				}
				edges = append(edges, stepsTreeEdge{Source: currentGroup.parentID, Target: sid})
			}
		} else {
			if currentGroup != nil {
				for _, memberID := range currentGroup.members {
					edges = append(edges, stepsTreeEdge{Source: memberID, Target: sid})
				}
				currentGroup = nil
			} else {
				edges = append(edges, stepsTreeEdge{Source: lastSequentialID, Target: sid})
			}
			prevSequentialID = lastSequentialID
			lastSequentialID = sid
		}
	}

	// Connect final step(s) to result, or approval node if present
	finalTarget := resultNodeID
	if approvalNodeID != "" {
		finalTarget = approvalNodeID
	}

	if currentGroup != nil {
		for _, memberID := range currentGroup.members {
			edges = append(edges, stepsTreeEdge{Source: memberID, Target: finalTarget})
		}
	} else {
		edges = append(edges, stepsTreeEdge{Source: lastSequentialID, Target: finalTarget})
	}

	// If approval node was injected, connect it to the result node
	if approvalNodeID != "" {
		edges = append(edges, stepsTreeEdge{Source: approvalNodeID, Target: resultNodeID})
	}

	return nodes, edges
}
