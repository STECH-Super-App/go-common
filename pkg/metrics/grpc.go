package metrics

import "github.com/prometheus/client_golang/prometheus"

// GRPCServerHandling is the fleet-wide gRPC server histogram (§3.2).
//
//	grpc_server_handling_seconds{grpc_service, grpc_method, grpc_code}
//
// grpc_code is the canonical code string ("OK", "NotFound", …). It is observed
// by middleware.MetricsUnaryServerInterceptor(); services do not touch it
// directly. grpcopts.NewServer runs that interceptor around streams too: media's
// DownloadMedia is the one method that streams.
var GRPCServerHandling = prometheus.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "grpc_server_handling_seconds",
		Help:    "gRPC server handling duration in seconds, by service, method and response code.",
		Buckets: DefaultBuckets,
	},
	[]string{"grpc_service", "grpc_method", "grpc_code"},
)

// GRPCServerCalls counts who calls a gRPC server.
//
//	grpc_server_calls_total{grpc_service, grpc_method, caller, actor_kind}
//
// caller is the calling service ("order-service"), or "unknown". actor_kind is who
// acts: person, agent, system, visitor, or "missing" when the call does not say.
// Nobody's id is a label. grpcopts.NewServer counts.
var GRPCServerCalls = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "grpc_server_calls_total",
		Help: "gRPC calls received, by service, method, calling service and kind of actor.",
	},
	[]string{"grpc_service", "grpc_method", "caller", "actor_kind"},
)

// GRPCClientActorMissing counts calls made from a context that does not say who
// acts, by the method called.
//
//	grpc_client_actor_missing_total{grpc_service, grpc_method}
//
// It moves in both modes of grpcopts.EnvClientActorMissing: a refused call never
// reaches a server, and code that swallows the error would hide it.
var GRPCClientActorMissing = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "grpc_client_actor_missing_total",
		Help: "gRPC calls made from a context that does not say who acts, by service and method: sent, or refused under GRPC_CLIENT_ACTOR_MISSING=refuse.",
	},
	[]string{"grpc_service", "grpc_method"},
)

func init() {
	Registry.MustRegister(GRPCServerHandling, GRPCServerCalls, GRPCClientActorMissing)
}
