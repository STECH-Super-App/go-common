package actorpb_test

import (
	"testing"

	eventsv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/actor/actorpb"
	"github.com/STECH-Super-App/go-common/pkg/errors"
)

const (
	userID  = "11111111-1111-4111-8111-111111111111"
	agentID = "22222222-2222-4222-8222-222222222222"
)

func TestRoundTrip(t *testing.T) {
	person, err := actor.Person(userID)
	require.NoError(t, err)
	agent, err := actor.Agent(agentID, userID)
	require.NoError(t, err)

	for _, tc := range []struct {
		actor actor.Actor
		wire  *eventsv1.Actor
	}{
		{person, &eventsv1.Actor{Kind: eventsv1.ActorKind_ACTOR_KIND_PERSON, UserId: userID}},
		{agent, &eventsv1.Actor{Kind: eventsv1.ActorKind_ACTOR_KIND_AGENT, UserId: userID, AgentId: agentID}},
		{actor.System("a.b"), &eventsv1.Actor{Kind: eventsv1.ActorKind_ACTOR_KIND_SYSTEM, Job: "a.b"}},
	} {
		assert.True(t, proto.Equal(tc.wire, actorpb.ToProto(tc.actor)), tc.wire)
		got, err := actorpb.FromProto(tc.wire)
		require.NoError(t, err)
		assert.Equal(t, tc.actor, got)
	}
}

func TestFromProto_RefusesWhatNoConstructorBuilds(t *testing.T) {
	for _, p := range []*eventsv1.Actor{
		nil, {},
		{UserId: userID},
		{Kind: eventsv1.ActorKind_ACTOR_KIND_PERSON, UserId: userID, AgentId: agentID},
		{Kind: eventsv1.ActorKind_ACTOR_KIND_SYSTEM, Job: "x"},
		{Kind: 99, UserId: userID},
	} {
		_, err := actorpb.FromProto(p)
		var app *errors.AppError
		require.ErrorAs(t, err, &app)
		assert.Equal(t, actor.ReasonInvalid, app.Reason)
	}
}
