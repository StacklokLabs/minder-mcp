// Package tools provides MCP tool implementations for Minder operations.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newToolResultError(msg string) *mcp.CallToolResult {
	res := &mcp.CallToolResult{}
	res.SetError(errors.New(msg))
	return res
}

func newToolResultText(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
	}
}

// marshalResult converts a value to pretty-printed JSON and returns it as an MCP tool result.
// On marshal failure, returns an error result (not a Go error).
//
//nolint:unparam // error return matches tool handler signature for direct return
func marshalResult(v any) (*mcp.CallToolResult, error) {
	// A nil result (e.g. a Get RPC returning no message) would encode as null,
	// which is not valid structuredContent and fails the output schema.
	if isNil(v) {
		return newToolResultError("no result returned"), nil
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return newToolResultError("failed to marshal response: " + err.Error()), nil
	}
	res := newToolResultText(string(data))
	// The same JSON as structured content, which the tool's output schema
	// describes. json.RawMessage avoids encoding the value a second time.
	res.StructuredContent = json.RawMessage(data)
	return res, nil
}

// MapGRPCError converts a gRPC error to a user-friendly error message.
//
//nolint:gocyclo // Switch statement on error codes is readable and complete
func MapGRPCError(err error) string {
	if err == nil {
		return ""
	}

	st, ok := status.FromError(err)
	if !ok {
		return err.Error()
	}

	switch st.Code() {
	case codes.OK:
		return ""
	case codes.Canceled:
		return "Request was canceled"
	case codes.Unknown:
		return "Unknown error: " + st.Message()
	case codes.InvalidArgument:
		return "Invalid argument: " + st.Message()
	case codes.DeadlineExceeded:
		return "Request timed out"
	case codes.NotFound:
		return "Not found: " + st.Message()
	case codes.AlreadyExists:
		return "Already exists: " + st.Message()
	case codes.PermissionDenied:
		return "Permission denied: " + st.Message()
	case codes.ResourceExhausted:
		return "Resource exhausted: " + st.Message()
	case codes.FailedPrecondition:
		return "Failed precondition: " + st.Message()
	case codes.Aborted:
		return "Operation aborted: " + st.Message()
	case codes.OutOfRange:
		return "Out of range: " + st.Message()
	case codes.Unimplemented:
		return "Operation not implemented"
	case codes.Internal:
		return "Internal server error"
	case codes.Unavailable:
		return "Service unavailable"
	case codes.DataLoss:
		return "Data loss error"
	case codes.Unauthenticated:
		return "Authentication required: " + st.Message()
	default:
		return st.Message()
	}
}

// checkHealth verifies the Minder server is available by calling the health check endpoint.
// Returns nil if healthy, or an MCP error result if the server is unavailable.
func checkHealth(ctx context.Context, client MinderClient) *mcp.CallToolResult {
	_, err := client.Health().CheckHealth(ctx, &minderv1.CheckHealthRequest{})
	if err != nil {
		st, ok := status.FromError(err)
		if ok && st.Code() == codes.Unavailable {
			return newToolResultError("Minder server is unavailable. Please check if the server is running and accessible.")
		}
		// For other connection errors (deadline exceeded, etc.), provide a clear message
		if ok && (st.Code() == codes.DeadlineExceeded || st.Code() == codes.Canceled) {
			return newToolResultError("Unable to reach Minder server: " + MapGRPCError(err))
		}
		// For non-gRPC errors (like connection refused), provide a generic message
		if !ok {
			return newToolResultError("Unable to connect to Minder server: " + err.Error())
		}
		// For other gRPC errors during health check, the server might be having issues
		if st.Code() == codes.Internal {
			return newToolResultError("Minder server health check failed: the server may be experiencing issues")
		}
	}
	return nil
}

// isNil reports whether v is nil or a nil pointer, map or slice.
func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	k := rv.Kind()
	return (k == reflect.Pointer || k == reflect.Map || k == reflect.Slice) && rv.IsNil()
}
