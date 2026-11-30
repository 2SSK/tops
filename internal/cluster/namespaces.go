package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Namespace is one namespace as a frontend lists it.
type Namespace struct {
	Name      string
	State     string // registered, deprecated, deleted
	Retention time.Duration
}

// Namespaces is every namespace node's frontend lists, temporal-system among them, by name.
func (r *Reader) Namespaces(ctx context.Context, node string) ([]Namespace, error) {
	conn, err := r.conn(node)
	if err != nil {
		return nil, err
	}
	client := workflowservice.NewWorkflowServiceClient(conn)
	out := []Namespace{}
	var token []byte
	for {
		resp, err := client.ListNamespaces(ctx, &workflowservice.ListNamespacesRequest{PageSize: 100, NextPageToken: token})
		if err != nil {
			return nil, fmt.Errorf("list the namespaces through %s: %w", node, err)
		}
		for _, ns := range resp.GetNamespaces() {
			out = append(out, Namespace{
				Name:      ns.GetNamespaceInfo().GetName(),
				State:     strings.ToLower(strings.TrimPrefix(ns.GetNamespaceInfo().GetState().String(), "NAMESPACE_STATE_")),
				Retention: ns.GetConfig().GetWorkflowExecutionRetentionTtl().AsDuration(),
			})
		}
		if token = resp.GetNextPageToken(); len(token) == 0 {
			break
		}
	}
	slices.SortFunc(out, func(a, b Namespace) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Register creates the namespace name through node's frontend, local to this cluster.
func (r *Reader) Register(ctx context.Context, node, name string, retention time.Duration) error {
	conn, err := r.conn(node)
	if err != nil {
		return err
	}
	_, err = workflowservice.NewWorkflowServiceClient(conn).RegisterNamespace(ctx, &workflowservice.RegisterNamespaceRequest{
		Namespace:                        name,
		WorkflowExecutionRetentionPeriod: durationpb.New(retention),
	})
	if err != nil {
		return fmt.Errorf("register %s through %s: %w", name, node, err)
	}
	return nil
}

// SetRetention changes how long name keeps closed workflows, through node's frontend. Nothing
// else of the namespace changes: Temporal updates only the fields a request sets.
func (r *Reader) SetRetention(ctx context.Context, node, name string, retention time.Duration) error {
	conn, err := r.conn(node)
	if err != nil {
		return err
	}
	_, err = workflowservice.NewWorkflowServiceClient(conn).UpdateNamespace(ctx, &workflowservice.UpdateNamespaceRequest{
		Namespace: name,
		Config:    &namespacepb.NamespaceConfig{WorkflowExecutionRetentionTtl: durationpb.New(retention)},
	})
	if err != nil {
		return fmt.Errorf("set the retention of %s through %s: %w", name, node, err)
	}
	return nil
}
