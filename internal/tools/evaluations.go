package tools

import (
	"context"
	"time"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type listEvaluationHistoryInput struct {
	ProjectID         string  `json:"project_id,omitempty"`
	ProfileName       string  `json:"profile_name,omitempty"`
	EntityType        string  `json:"entity_type,omitempty"`
	EntityName        string  `json:"entity_name,omitempty"`
	EvaluationStatus  string  `json:"evaluation_status,omitempty"`
	RemediationStatus string  `json:"remediation_status,omitempty"`
	AlertStatus       string  `json:"alert_status,omitempty"`
	From              string  `json:"from,omitempty"`
	To                string  `json:"to,omitempty"`
	Cursor            string  `json:"cursor,omitempty"`
	PageSize          float64 `json:"page_size,omitempty"`
	LabelFilter       *string `json:"label_filter,omitempty"`
}

//nolint:gocyclo // complexity is inherent to the number of supported filter parameters
func (t *Tools) listEvaluationHistory(ctx context.Context, input listEvaluationHistoryInput) (*mcp.CallToolResult, error) {
	client, err := t.getClient(ctx)
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	defer func() { _ = client.Close() }()

	if errResult := checkHealth(ctx, client); errResult != nil {
		return errResult, nil
	}

	projectID := input.ProjectID
	profileName := input.ProfileName
	entityType := input.EntityType
	entityName := input.EntityName
	evalStatus := input.EvaluationStatus
	remediationStatus := input.RemediationStatus
	alertStatus := input.AlertStatus
	fromStr := input.From
	toStr := input.To
	cursor := input.Cursor
	pageSize := int(input.PageSize)
	labelFilter := "*" // Default to "*" to include all profiles
	if input.LabelFilter != nil {
		labelFilter = *input.LabelFilter
	}

	// Parse time filters once
	var fromTime, toTime *timestamppb.Timestamp
	if fromStr != "" {
		if ts, err := time.Parse(time.RFC3339, fromStr); err == nil {
			fromTime = timestamppb.New(ts)
		}
	}
	if toStr != "" {
		if ts, err := time.Parse(time.RFC3339, toStr); err == nil {
			toTime = timestamppb.New(ts)
		}
	}

	// Use multi-project aggregation when no project_id specified
	// Note: pagination only works within a single project when aggregating
	evaluations, err := forEachProject(
		ctx, client, projectID,
		func(ctx context.Context, projID string) ([]*minderv1.EvaluationHistory, error) {
			reqProto := &minderv1.ListEvaluationHistoryRequest{
				Context: &minderv1.Context{
					Project: &projID,
				},
			}

			if profileName != "" {
				reqProto.ProfileName = []string{profileName}
			}
			if entityType != "" {
				reqProto.EntityType = []string{entityType}
			}
			if entityName != "" {
				reqProto.EntityName = []string{entityName}
			}
			if evalStatus != "" {
				reqProto.Status = []string{evalStatus}
			}
			if remediationStatus != "" {
				reqProto.Remediation = []string{remediationStatus}
			}
			if alertStatus != "" {
				reqProto.Alert = []string{alertStatus}
			}
			if labelFilter != "" {
				reqProto.LabelFilter = []string{labelFilter}
			}
			if fromTime != nil {
				reqProto.From = fromTime
			}
			if toTime != nil {
				reqProto.To = toTime
			}

			// Add pagination parameters (advanced cursor)
			if cursor != "" || pageSize > 0 {
				reqProto.Cursor = &minderv1.Cursor{}
				if cursor != "" {
					reqProto.Cursor.Cursor = cursor
				}
				if pageSize > 0 && pageSize <= 100 {
					reqProto.Cursor.Size = uint32(pageSize) //nolint:gosec // pageSize is bounded by schema validation (1-100)
				}
			}

			resp, err := client.EvalResults().ListEvaluationHistory(ctx, reqProto)
			if err != nil {
				return nil, err
			}
			return resp.Data, nil
		})
	if err != nil {
		return newToolResultError(MapGRPCError(err)), nil
	}

	// Build response (pagination info not reliable when aggregating multiple projects)
	return marshalResult(resultList[*minderv1.EvaluationHistory]{Results: nonNil(evaluations)})
}
