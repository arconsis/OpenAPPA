package appakagentadk

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	kagentsession "github.com/kagent-dev/kagent/go/adk/pkg/session"
	"google.golang.org/adk/v2/session"
)

// kagent 1.0 stores every conversation under one native id. The gate
// must still see one trajectory per conversation.
func TestConversationsWithOneNativeSessionIDStayApart(t *testing.T) {
	service, err := kagentsession.NewLocalSessionService("sqlite:///" + filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	type key struct{}
	p, err := New(Config{RuntimeURL: "http://appa", ContextID: func(ctx context.Context) string {
		id, _ := ctx.Value(key{}).(string)
		return id
	}})
	if err != nil {
		t.Fatal(err)
	}
	request := func(user string) context.Context {
		ctx, _ := a2asrv.NewCallContext(context.Background(), a2asrv.NewServiceParams(map[string][]string{UserHeader: {user}}))
		return ctx
	}
	sessions := WithRequestHeaders(service)
	created, err := sessions.Create(request("ana"), &session.CreateRequest{AppName: "app", UserID: "ana", SessionID: "ctx-1"})
	if err != nil {
		t.Fatal(err)
	}
	if created.Session.ID() == "ctx-1" {
		t.Skip("kagent keeps the public id as the session id again")
	}
	if got := lineageHeader(created.Session, UserHeader); got != "ana" {
		t.Errorf("the caller landed as %q", got)
	}
	first := p.classify(context.WithValue(context.Background(), key{}, "ctx-1"), created.Session)
	second := p.classify(context.WithValue(context.Background(), key{}, "ctx-2"), created.Session)
	if first.rootID != "ctx-1" || second.rootID != "ctx-2" || first.childID != "" {
		t.Errorf("conversations share a trajectory: %+v %+v", first, second)
	}
	if none := p.classify(context.Background(), created.Session); none.rootID != "" {
		t.Errorf("a run without a context id became trajectory %q", none.rootID)
	}
	again, err := sessions.Get(request("ben"), &session.GetRequest{AppName: "app", UserID: "ben", SessionID: "ctx-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := lineageHeader(again.Session, UserHeader); got != "ben" {
		t.Errorf("a later request kept the earlier caller: %q", got)
	}
}
