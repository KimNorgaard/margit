package metrics

import "context"

// Workload is the kind of work that causes a store call. It is a label value.
type Workload string

// The workloads. WorkloadOther is every context without one.
const (
	WorkloadPush        Workload = "push"
	WorkloadFetch       Workload = "fetch"
	WorkloadCheckReport Workload = "check_report"
	WorkloadWebhooks    Workload = "webhooks"
	WorkloadMaintenance Workload = "maintenance"
	WorkloadOther       Workload = "other"
)

type workloadKey struct{}

// WithWorkload returns a copy of ctx for work of kind w.
func WithWorkload(ctx context.Context, w Workload) context.Context {
	return context.WithValue(ctx, workloadKey{}, w)
}

// WorkloadOf returns the workload of ctx.
func WorkloadOf(ctx context.Context) Workload {
	if w, ok := ctx.Value(workloadKey{}).(Workload); ok {
		return w
	}
	return WorkloadOther
}
