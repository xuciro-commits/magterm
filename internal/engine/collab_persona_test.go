package engine

import (
	"testing"
)

func TestEngineerPersonaAutoAssignSelfCheckinAndSendByName(t *testing.T) {
	s, _, pGem, wsRoot := setupAXTestStore(t)
	if _, err := s.NewClient(Admin, "claude", "ws"); err != nil {
		t.Fatal(err)
	}
	pClaude := Principal{Name: "claude", Workspace: "ws"}

	// 1. Auto-assigned personas on first touch are non-empty, gendered, and non-colliding.
	w1 := s.TouchWorker(pGem, CollabTouchInput{SessionKey: "s_gem_1", Task: "任务一", Cwd: wsRoot})
	w2 := s.TouchWorker(pClaude, CollabTouchInput{SessionKey: "s_claude_1", Task: "任务二", Cwd: wsRoot})
	if w1.EngineerName == "" || (w1.EngineerGender != "male" && w1.EngineerGender != "female") {
		t.Fatalf("expected auto engineer persona on w1, got %+v", w1)
	}
	if w2.EngineerName == "" || w2.EngineerName == w1.EngineerName {
		t.Fatalf("expected distinct auto engineer persona on w2, got w1=%s w2=%s", w1.EngineerName, w2.EngineerName)
	}

	// 2. AI self-naming on checkin succeeds when unique, and refuses collision by keeping roster name.
	w2Checked, err := s.CheckinWorker(pClaude, "s_claude_1", nil, CollabCheckinSpec{
		Handle: w2.SelfHandle(),
		Name:   "苏映雪",
		Gender: "女",
		Role:   "前端重构",
	})
	if err != nil {
		t.Fatal(err)
	}
	if w2Checked.EngineerName != "苏映雪" || w2Checked.EngineerGender != "female" {
		t.Fatalf("expected self-chosen persona 苏映雪/female, got %+v", w2Checked)
	}

	// w1 attempts to claim "苏映雪" (already taken by w2) -> keeps w1's distinct roster name!
	w1Checked, err := s.CheckinWorker(pGem, "s_gem_1", nil, CollabCheckinSpec{
		Handle: w1.SelfHandle(),
		Name:   "苏映雪",
		Role:   "后端审计",
	})
	if err != nil {
		t.Fatal(err)
	}
	if w1Checked.EngineerName == "苏映雪" || w1Checked.EngineerName != w1.EngineerName {
		t.Fatalf("expected collision to preserve %q, got %q", w1.EngineerName, w1Checked.EngineerName)
	}

	// 3. Owner rename rejects duplicate active name, accepts unique name.
	dup := "苏映雪"
	if _, err := s.SetWorkerPersona(w1.ID, &dup, nil, nil); err == nil {
		t.Fatal("expected duplicate owner rename to fail")
	}
	unique := "陆星河"
	male := "male"
	renamed, err := s.SetWorkerPersona(w1.ID, &unique, &male, nil)
	if err != nil || renamed.EngineerName != "陆星河" || renamed.EngineerGender != "male" {
		t.Fatalf("expected owner rename to 陆星河/male, got %+v err=%v", renamed, err)
	}

	// 4. Sending message directly by EngineerName routes to the exact worker!
	msg, _, err := s.SendCollabMessage(Admin, "owner", CollabSendSpec{
		To:   "苏映雪",
		Kind: "steer",
		Body: "按工程师姓名直达投递测试",
	})
	if err != nil {
		t.Fatalf("send by engineer name failed: %v", err)
	}
	if msg.ToWorker != w2.ID || msg.ToActor != "claude" {
		t.Fatalf("expected message routed to %s, got actor=%s worker=%s", w2.ID, msg.ToActor, msg.ToWorker)
	}
}
