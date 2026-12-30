package events_test

// go-common#163: the transaction the deduplicator opens for an event — the one
// its claim, a HandleTx handler and a HandlePrepared apply run in — runs at the
// level WithIsolationLevel names, and at the database's default without it.

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	usersv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/users/v1"
	"github.com/STECH-Super-App/go-common/pkg/events"
)

func TestPG_DedupTransactionRunsAtTheConfiguredIsolationLevel(t *testing.T) {
	pool := migratedPool(t)
	var serverDefault string
	require.NoError(t, pool.QueryRow(context.Background(), `SHOW default_transaction_isolation`).Scan(&serverDefault))

	// A pinned level proves something only when it differs from the default.
	pinned := pgx.Serializable
	if serverDefault == string(pinned) {
		pinned = pgx.RepeatableRead
	}

	cases := []struct {
		name string
		opts []events.DedupOption
		want string
	}{
		{name: "default", want: serverDefault},
		{name: "pinned", opts: []events.DedupOption{events.WithIsolationLevel(pinned)}, want: string(pinned)},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/HandleTx", func(t *testing.T) {
			reader := &greedyReader{msgs: []kafka.Message{userRegisteredMsg(t, "e-iso-tx-"+tc.name)}}
			disp := isolationDisp(pool, reader, tc.opts...)
			var got string
			events.HandleTx(disp, func(ctx context.Context, tx events.Tx, _ *usersv1.UserRegistered) error {
				return tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&got)
			})

			require.ErrorIs(t, runOne(t, disp, reader), context.Canceled)
			assert.Equal(t, tc.want, got)
		})
		t.Run(tc.name+"/HandlePrepared", func(t *testing.T) {
			reader := &greedyReader{msgs: []kafka.Message{userRegisteredMsg(t, "e-iso-prepared-"+tc.name)}}
			disp := isolationDisp(pool, reader, tc.opts...)
			var got string
			events.HandlePrepared(disp,
				func(context.Context, *usersv1.UserRegistered) (struct{}, error) { return struct{}{}, nil },
				func(ctx context.Context, tx events.Tx, _ *usersv1.UserRegistered, _ struct{}) error {
					return tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&got)
				})

			require.ErrorIs(t, runOne(t, disp, reader), context.Canceled)
			assert.Equal(t, tc.want, got)
		})
	}
}

// The level is written into BEGIN as text, so only the four pgx constants are
// taken: a typo would otherwise fail every event's BEGIN at run time, and a
// value read from configuration would be SQL. Refused at construction, loudly.
func TestNewPostgresDeduplicator_RefusesAnUnknownIsolationLevel(t *testing.T) {
	// pgxpool.New connects lazily, so no database is needed to build one.
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none")
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	for _, level := range []pgx.TxIsoLevel{"", "snapshot", "serializable deferrable"} {
		assert.Panics(t, func() { events.NewPostgresDeduplicator(pool, events.WithIsolationLevel(level)) }, "level %q", level)
	}
	for _, level := range []pgx.TxIsoLevel{pgx.ReadUncommitted, pgx.ReadCommitted, pgx.RepeatableRead, pgx.Serializable} {
		assert.NotPanics(t, func() { events.NewPostgresDeduplicator(pool, events.WithIsolationLevel(level)) }, "level %q", level)
	}
}

func isolationDisp(pool *pgxpool.Pool, reader events.Reader, opts ...events.DedupOption) *events.Dispatcher {
	return newDispWith(events.NewPostgresDeduplicator(pool, opts...), reader, &fakeWriter{},
		events.WithRetryWindow(5*time.Second), events.WithGroup("g"))
}
