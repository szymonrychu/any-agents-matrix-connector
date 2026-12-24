package settings_test

import (
	"context"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

func TestActor_TravelsInTheContext(t *testing.T) {
	ctx := settings.WithActor(context.Background(), settings.Actor{By: "person:abc", From: "page"})
	got, ok := settings.ActorFrom(ctx)
	if !ok || got.By != "person:abc" || got.From != "page" {
		t.Errorf("actor = %+v, %v", got, ok)
	}
}

func TestActor_AContextWithoutOneHasNone(t *testing.T) {
	if got, ok := settings.ActorFrom(context.Background()); ok || got != (settings.Actor{}) {
		t.Errorf("actor = %+v, %v", got, ok)
	}
}
