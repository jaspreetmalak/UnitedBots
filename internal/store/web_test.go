package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

// signUp makes an account with its own workspace.
func signUp(t *testing.T, st *store.Store, email, workspace string) store.User {
	t.Helper()
	u, err := st.SignUp(context.Background(), store.NewAccount{
		Email: email, PasswordHash: "hash-of-" + email,
		WorkspaceID: workspace, WorkspaceName: workspace, Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("sign up %s: %v", email, err)
	}
	return u
}

func TestSignUpMakesAUserWithItsOwnWorkspace(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()

	ann := signUp(t, st, "ann@example.com", "ws-ann")
	if ann.Workspace != "ws-ann" || ann.Email != "ann@example.com" || ann.ID == 0 {
		t.Fatalf("user = %+v", ann)
	}
	topics, err := st.TopicNames(ctx, "ws-ann")
	if err != nil {
		t.Fatal(err)
	}
	if len(topics) != 1 || topics[0] != "general" {
		t.Fatalf("a new account's topics = %v, want only general", topics)
	}

	// The same email again fails, and leaves no half-made workspace behind.
	_, err = st.SignUp(ctx, store.NewAccount{Email: "ann@example.com", PasswordHash: "x",
		WorkspaceID: "ws-second", WorkspaceName: "Second", Now: time.Now()})
	if !errors.Is(err, store.ErrEmailTaken) {
		t.Fatalf("signing up twice = %v, want ErrEmailTaken", err)
	}
	all, err := st.ListWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range all {
		if w.ID == "ws-second" {
			t.Fatal("a refused sign-up left its workspace behind")
		}
	}

	// A taken workspace id is a conflict of its own, so the caller can
	// retry with another id.
	_, err = st.SignUp(ctx, store.NewAccount{Email: "bob@example.com", PasswordHash: "x",
		WorkspaceID: "ws-ann", WorkspaceName: "Bob", Now: time.Now()})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reusing a workspace id = %v, want ErrConflict", err)
	}
	if _, err := st.UserByEmail(ctx, "bob@example.com"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused sign-up left its user behind: %v", err)
	}

	got, err := st.UserByEmail(ctx, "ann@example.com")
	if err != nil || got.ID != ann.ID || got.Workspace != "ws-ann" || got.PasswordHash != "hash-of-ann@example.com" {
		t.Fatalf("UserByEmail = %+v, %v", got, err)
	}
}

func TestSessionsLeadToTheirOwnWorkspaceOnly(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)

	ann := signUp(t, st, "ann@example.com", "ws-ann")
	bob := signUp(t, st, "bob@example.com", "ws-bob")
	annToken, bobToken := []byte("ann-session-token-hash"), []byte("bob-session-token-hash")
	if err := st.CreateSession(ctx, annToken, ann, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, bobToken, bob, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	sess, err := st.SessionByToken(ctx, annToken, now)
	if err != nil || sess.Workspace != "ws-ann" || sess.Email != "ann@example.com" || sess.UserID != ann.ID {
		t.Fatalf("ann's session = %+v, %v", sess, err)
	}
	sess, err = st.SessionByToken(ctx, bobToken, now)
	if err != nil || sess.Workspace != "ws-bob" {
		t.Fatalf("bob's session = %+v, %v", sess, err)
	}

	// A session cannot be made for a user in a workspace that is not theirs:
	// the schema ties the pair together.
	forged := ann
	forged.Workspace = "ws-bob"
	if err := st.CreateSession(ctx, []byte("forged"), forged, now, now.Add(time.Hour)); err == nil {
		t.Fatal("a session for ann in bob's workspace was accepted")
	}

	// Expired, unknown and deleted sessions are all "not found".
	if _, err := st.SessionByToken(ctx, annToken, now.Add(time.Hour)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an expired session = %v, want ErrNotFound", err)
	}
	if _, err := st.SessionByToken(ctx, []byte("nobody"), now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unknown session = %v, want ErrNotFound", err)
	}
	if err := st.DeleteSession(ctx, annToken); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionByToken(ctx, annToken, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a deleted session = %v, want ErrNotFound", err)
	}
	if _, err := st.SessionByToken(ctx, bobToken, now); err != nil {
		t.Fatalf("deleting ann's session ended bob's: %v", err)
	}

	// Switching a workspace off ends its sessions at once, and only its own.
	if err := st.CreateSession(ctx, annToken, ann, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetWorkspaceDisabled(ctx, "ws-bob", true, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionByToken(ctx, bobToken, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a session in a switched-off workspace = %v, want ErrNotFound", err)
	}
	if _, err := st.SessionByToken(ctx, annToken, now); err != nil {
		t.Fatalf("switching bob's workspace off ended ann's session: %v", err)
	}

	// Pruning removes expired rows only.
	if err := st.PruneSessions(ctx, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, annToken, ann, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("the expired session row was not pruned: %v", err)
	}
}

func TestRecentUpdatesStayInTheirWorkspace(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	testdb.AddWorkspace(t, st, "acme")
	testdb.AddAgent(t, st, "claude")
	testdb.AddAgentIn(t, st, "acme", "claude")

	post := func(ws, summary string) {
		t.Helper()
		_, err := st.InsertUpdate(ctx, store.NewUpdate{
			Author: testdb.RefIn(ws, "claude"), Topic: "general", Summary: summary, Now: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	post(store.DefaultWorkspace, "default one")
	post("acme", "acme one")
	post(store.DefaultWorkspace, "default two")

	got, err := st.RecentUpdates(ctx, store.DefaultWorkspace, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Summary != "default two" || got[1].Summary != "default one" {
		t.Fatalf("default workspace's recent updates = %+v, want its own two, newest first", got)
	}
	got, err = st.RecentUpdates(ctx, "acme", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Summary != "acme one" {
		t.Fatalf("acme's recent updates = %+v, want only its own", got)
	}
	if got, _ := st.RecentUpdates(ctx, store.DefaultWorkspace, 1); len(got) != 1 || got[0].Summary != "default two" {
		t.Fatalf("limit 1 = %+v, want the newest only", got)
	}
}

func TestWakeTargetsStayInTheirWorkspace(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	testdb.AddWorkspace(t, st, "acme")
	testdb.AddAgent(t, st, "claude")
	testdb.AddAgentIn(t, st, "acme", "claude")
	testdb.AddAgentIn(t, st, "acme", "grok")

	save := func(who store.AgentRef, adapter, sealed string) {
		t.Helper()
		err := st.SaveWakeTarget(ctx, store.WakeTarget{Agent: who, Adapter: adapter, Sealed: []byte(sealed), UpdatedAt: now})
		if err != nil {
			t.Fatalf("save %s: %v", who, err)
		}
	}
	save(testdb.Ref("claude"), "claude", "sealed-default-claude")
	save(testdb.RefIn("acme", "claude"), "chatgpt", "sealed-acme-claude")
	save(testdb.RefIn("acme", "grok"), "grok", "sealed-acme-grok")

	// The same agent id in two workspaces holds two separate triggers.
	infos, err := st.WakeTargetInfos(ctx, store.DefaultWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].AgentID != "claude" || infos[0].Adapter != "claude" {
		t.Fatalf("default workspace's triggers = %+v, want only its own claude", infos)
	}
	infos, err = st.WakeTargetInfos(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 2 || infos[0].Adapter != "chatgpt" || infos[1].Adapter != "grok" {
		t.Fatalf("acme's triggers = %+v, want its own two", infos)
	}

	// Saving again replaces the one row for that agent, in that workspace.
	save(testdb.Ref("claude"), "grok", "sealed-default-claude-2")
	all, err := st.AllWakeTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bySealed := map[string]store.AgentRef{}
	for _, row := range all {
		bySealed[string(row.Sealed)] = row.Agent
	}
	if len(all) != 3 ||
		bySealed["sealed-default-claude-2"] != testdb.Ref("claude") ||
		bySealed["sealed-acme-claude"] != testdb.RefIn("acme", "claude") ||
		bySealed["sealed-acme-grok"] != testdb.RefIn("acme", "grok") {
		t.Fatalf("all triggers = %+v", all)
	}

	// Removing one workspace's trigger leaves the other's alone.
	if err := st.DeleteWakeTarget(ctx, testdb.Ref("claude")); err != nil {
		t.Fatal(err)
	}
	if infos, _ := st.WakeTargetInfos(ctx, store.DefaultWorkspace); len(infos) != 0 {
		t.Fatalf("after removing, default workspace's triggers = %+v", infos)
	}
	if infos, _ := st.WakeTargetInfos(ctx, "acme"); len(infos) != 2 {
		t.Fatalf("removing default's trigger changed acme's: %+v", infos)
	}
	// Removing by an agent id that only another workspace has does nothing.
	if err := st.DeleteWakeTarget(ctx, testdb.Ref("grok")); err != nil {
		t.Fatal(err)
	}
	if infos, _ := st.WakeTargetInfos(ctx, "acme"); len(infos) != 2 {
		t.Fatalf("removing default/grok changed acme's triggers: %+v", infos)
	}

	// A trigger cannot be saved for an agent the workspace does not have.
	err = st.SaveWakeTarget(ctx, store.WakeTarget{Agent: testdb.Ref("grok"), Adapter: "grok", Sealed: []byte("x"), UpdatedAt: now})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("saving a trigger for another workspace's agent = %v, want ErrNotFound", err)
	}

	// Switched-off agents and workspaces are left out of what the
	// dispatcher gets.
	if err := st.SetAgentDisabled(ctx, testdb.RefIn("acme", "grok"), true, now); err != nil {
		t.Fatal(err)
	}
	all, _ = st.AllWakeTargets(ctx)
	if len(all) != 1 || !bytes.Equal(all[0].Sealed, []byte("sealed-acme-claude")) {
		t.Fatalf("with grok switched off, all triggers = %+v", all)
	}
	if err := st.SetWorkspaceDisabled(ctx, "acme", true, now); err != nil {
		t.Fatal(err)
	}
	if all, _ = st.AllWakeTargets(ctx); len(all) != 0 {
		t.Fatalf("with acme switched off, all triggers = %+v", all)
	}
}

// Saving a trigger starts the agent at the end of its own workspace's feed,
// so it is not woken for everything posted before the trigger existed.
func TestSavingAWakeTargetStartsAtTheWorkspaceHead(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	testdb.AddWorkspace(t, st, "acme")
	testdb.AddAgent(t, st, "claude")
	testdb.AddAgentIn(t, st, "acme", "claude")
	for i := 0; i < 3; i++ {
		if _, err := st.InsertUpdate(ctx, store.NewUpdate{Author: testdb.Ref("claude"), Topic: "general", Summary: "old", Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.InsertUpdate(ctx, store.NewUpdate{Author: testdb.RefIn("acme", "claude"), Topic: "general", Summary: "old", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, who := range []store.AgentRef{testdb.Ref("claude"), testdb.RefIn("acme", "claude")} {
		if err := st.SaveWakeTarget(ctx, store.WakeTarget{Agent: who, Adapter: "claude", Sealed: []byte("x"), UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	for who, want := range map[store.AgentRef]int64{testdb.Ref("claude"): 3, testdb.RefIn("acme", "claude"): 1} {
		states, err := st.WakeStates(ctx, who.Workspace)
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 1 || states[0].AgentID != who.ID || states[0].Cursor != want {
			t.Errorf("%s: wake states = %+v, want one that starts at its own workspace's head %d", who, states, want)
		}
	}
}
