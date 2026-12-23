package tracing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
)

// go-common#125: the service-name resource used to carry this package's
// semconv schema URL, so merging it into sdkresource.Default() failed on every
// otel/sdk whose schema differs and the service booted with a WARN and a
// service.name-only resource. Built schemaless, it keeps Default()'s
// attributes and schema whatever sdk the consumer resolves.
func TestServiceResourceKeepsSDKDefaults(t *testing.T) {
	res := serviceResource("svc")

	assertAttr(t, res, semconv.ServiceNameKey, "svc")
	_, hasLang := res.Set().Value(semconv.TelemetrySDKLanguageKey)
	assert.True(t, hasLang, "telemetry.sdk.language from Default() must survive")
	_, hasName := res.Set().Value(semconv.TelemetrySDKNameKey)
	assert.True(t, hasName, "telemetry.sdk.name from Default() must survive")
	assert.Equal(t, sdkresource.Default().SchemaURL(), res.SchemaURL())
}

// The consumer case itself: Default() of an otel/sdk whose schema differs from
// this package's semconv import (every consumer that resolved a newer sdk). The
// merge must keep the base's attributes and schema, not fall back.
func TestWithServiceNameOverAnotherSDKSchema(t *testing.T) {
	const newerSDKSchema = "https://opentelemetry.io/schemas/1.99.0"
	base := sdkresource.NewWithAttributes(newerSDKSchema,
		semconv.TelemetrySDKLanguageGo, semconv.TelemetrySDKName("opentelemetry"))

	res := withServiceName(base, "svc")

	assertAttr(t, res, semconv.ServiceNameKey, "svc")
	assertAttr(t, res, semconv.TelemetrySDKNameKey, "opentelemetry")
	assert.Equal(t, newerSDKSchema, res.SchemaURL())
}

// A schemaless side never conflicts, whatever schema the other side carries —
// the property serviceResource relies on when a service's sdk moves on.
func TestSchemalessMergeNeverConflicts(t *testing.T) {
	named := sdkresource.NewSchemaless(semconv.ServiceName("svc"))
	for _, schema := range []string{
		"https://opentelemetry.io/schemas/1.4.0",
		"https://opentelemetry.io/schemas/1.99.0",
		semconv.SchemaURL,
	} {
		other := sdkresource.NewWithAttributes(schema, attribute.String("host.name", "h"))
		merged, err := sdkresource.Merge(other, named)
		require.NoError(t, err, "schema %s", schema)
		assert.Equal(t, schema, merged.SchemaURL())
		assertAttr(t, merged, semconv.ServiceNameKey, "svc")

		// The failure the old code hit: two different non-empty schema URLs.
		stamped := sdkresource.NewWithAttributes("https://opentelemetry.io/schemas/0.0.1", semconv.ServiceName("svc"))
		_, err = sdkresource.Merge(other, stamped)
		assert.ErrorIs(t, err, sdkresource.ErrSchemaURLConflict, "control: schema %s", schema)
	}
}

func assertAttr(t *testing.T, res *sdkresource.Resource, key attribute.Key, want string) {
	t.Helper()
	v, ok := res.Set().Value(key)
	require.True(t, ok, "%s missing", key)
	assert.Equal(t, want, v.AsString())
}
