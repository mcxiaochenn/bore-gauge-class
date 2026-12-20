package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func evalNear(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.0001 {
		t.Fatalf("%s = %.4f，期望 %.4f", label, got, want)
	}
}

func evalIntsEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestEvalRubricShape(t *testing.T) {
	if len(evalItems) != 5 {
		t.Fatalf("evalItems 应有 5 项，实际 %d", len(evalItems))
	}
	sum := 0
	for i, it := range evalItems {
		if it.Key == "" || it.Title == "" || it.Rule == "" || it.Max <= 0 {
			t.Fatalf("第 %d 项不完整: %+v", i, it)
		}
		sum += it.Max
	}
	if sum != 100 {
		t.Fatalf("五项配分合计 = %d，期望 100", sum)
	}
	if evalSelfWeight != 0.20 || evalPeerWeight != 0.20 || evalTeacherWeight != 0.60 {
		t.Fatalf("权重不对: %v/%v/%v", evalSelfWeight, evalPeerWeight, evalTeacherWeight)
	}
	rub := evalRubric()
	if len(rub.Items) != 5 || rub.Weights.Teacher != evalTeacherWeight {
		t.Fatalf("evalRubric 不完整: %+v", rub)
	}
}

func TestValidateEvalScores(t *testing.T) {
	valid := [][]int{
		{0, 0, 0, 0, 0},
		{15, 25, 25, 20, 15},
		{13, 24, 23, 18, 13},
	}
	for _, scores := range valid {
		if err := validateEvalScores(scores); err != nil {
			t.Fatalf("合法分数 %v 被拒: %v", scores, err)
		}
	}
	invalid := [][]int{
		nil,
		{0, 0, 0, 0},
		{0, 0, 0, 0, 0, 0},
		{-1, 0, 0, 0, 0},
		{15, 25, 25, 20, 16},
		{16, 25, 25, 20, 15},
		{15, 26, 25, 20, 15},
	}
	for _, scores := range invalid {
		if err := validateEvalScores(scores); !errors.Is(err, ErrBadEvalScores) {
			t.Fatalf("非法分数 %v 应返回 ErrBadEvalScores，实际 %v", scores, err)
		}
	}
}

func TestBuildEvalView(t *testing.T) {
	self := []int{13, 24, 23, 18, 13}
	p1 := []int{14, 22, 24, 17, 12}
	teacher := []int{12, 25, 23, 19, 14}

	one := buildEvalView(&StudentEval{
		Self:    &EvalSheet{Scores: self},
		Peers:   map[string]*EvalSheet{"p1": {Scores: p1}},
		Teacher: &EvalSheet{Scores: teacher},
	})
	if !one.Ready || one.Total == nil {
		t.Fatalf("三边齐全应 ready: %+v", one)
	}
	wantOne := []float64{12.6, 24.2, 23.2, 18.4, 13.4}
	if len(one.Weighted) != len(wantOne) {
		t.Fatalf("weighted 长度 = %d", len(one.Weighted))
	}
	for i := range wantOne {
		evalNear(t, "weighted[single]", one.Weighted[i], wantOne[i])
	}
	evalNear(t, "total[single]", *one.Total, 91.8)
	if one.PeerCount != 1 || !evalIntsEqual(one.SelfScores, self) || !evalIntsEqual(one.TeacherScores, teacher) {
		t.Fatalf("原始分回显不对: %+v", one)
	}

	// 多份互评：按份平均，再乘 20%。
	p2 := []int{11, 20, 20, 15, 11}
	p3 := []int{15, 22, 25, 17, 15}
	multi := buildEvalView(&StudentEval{
		Self:    &EvalSheet{Scores: self},
		Peers:   map[string]*EvalSheet{"p1": {Scores: p2}, "p2": {Scores: p3}},
		Teacher: &EvalSheet{Scores: teacher},
	})
	if !multi.Ready || multi.Total == nil || multi.PeerCount != 2 {
		t.Fatalf("多份互评结果不完整: %+v", multi)
	}
	wantAvg := []float64{13, 21, 22.5, 16, 13}
	wantW := []float64{12.4, 24.0, 22.9, 18.2, 13.6}
	for i := range wantAvg {
		evalNear(t, "peer_avg", multi.PeerAvg[i], wantAvg[i])
		evalNear(t, "weighted[multi]", multi.Weighted[i], wantW[i])
	}
	evalNear(t, "total[multi]", *multi.Total, 91.1)

	// 缺任意一边都不出分、不算 total。
	noTeach := buildEvalView(&StudentEval{Self: &EvalSheet{Scores: self}, Peers: map[string]*EvalSheet{"p1": {Scores: p1}}})
	if noTeach.Ready || noTeach.Total != nil || noTeach.Weighted != nil || len(noTeach.PeerAvg) != 5 {
		t.Fatalf("缺师评不应出分: %+v", noTeach)
	}
	noPeer := buildEvalView(&StudentEval{Self: &EvalSheet{Scores: self}, Teacher: &EvalSheet{Scores: teacher}})
	if noPeer.Ready || noPeer.Total != nil || noPeer.PeerCount != 0 || noPeer.PeerAvg != nil {
		t.Fatalf("缺互评不应出分: %+v", noPeer)
	}
	noSelf := buildEvalView(&StudentEval{Peers: map[string]*EvalSheet{"p1": {Scores: p1}}, Teacher: &EvalSheet{Scores: teacher}})
	if noSelf.Ready || noSelf.Total != nil || len(noSelf.PeerAvg) != 5 {
		t.Fatalf("缺自评不应出分: %+v", noSelf)
	}
	empty := buildEvalView(nil)
	if empty.Ready || empty.Total != nil || empty.PeerCount != 0 {
		t.Fatalf("nil 评价视图不对: %+v", empty)
	}

	// 全部满分 -> 100。
	full := []int{15, 25, 25, 20, 15}
	all := buildEvalView(&StudentEval{
		Self:    &EvalSheet{Scores: full},
		Peers:   map[string]*EvalSheet{"p1": {Scores: full}},
		Teacher: &EvalSheet{Scores: full},
	})
	if !all.Ready || all.Total == nil {
		t.Fatalf("满分应 ready")
	}
	evalNear(t, "total[full]", *all.Total, 100)
}

func TestEvalMidpointUsesExactHalfUp(t *testing.T) {
	// 第 2 项满分 25：自评 12、师评 23、8 份互评总和 69（7×9+6）。
	// 互评均分 8.625，应为 12×0.2+8.625×0.2+23×0.6 = 17.925 -> 17.93（不是 17.92）。
	peers := make(map[string]*EvalSheet, 8)
	for i := 0; i < 8; i++ {
		zero := 9
		if i == 7 {
			zero = 6
		}
		peers[fmt.Sprintf("p%d", i)] = &EvalSheet{Scores: []int{10, zero, 10, 10, 10}}
	}
	v := buildEvalView(&StudentEval{
		Self:    &EvalSheet{Scores: []int{10, 12, 10, 10, 10}},
		Peers:   peers,
		Teacher: &EvalSheet{Scores: []int{10, 23, 10, 10, 10}},
	})
	if !v.Ready || v.Total == nil || v.PeerCount != 8 {
		t.Fatalf("8 份互评应 ready: %+v", v)
	}
	evalNear(t, "peer_avg[zero]", v.PeerAvg[1], 8.625)
	want := []float64{10, 17.93, 10, 10, 10}
	for i := range want {
		evalNear(t, "weighted[midpoint]", v.Weighted[i], want[i])
	}
	evalNear(t, "total[midpoint]", *v.Total, 57.93)
	if got := fmt.Sprintf("%.2f", v.Weighted[1]); got != "17.93" {
		t.Fatalf("17.925 应 half-up 到 17.93，实际 %s", got)
	}
}

func TestEvalStoreFlowPersistenceReset(t *testing.T) {
	st, path := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	sidA, _, _ := st.Login("admin", "机械2451", "01", "张三")
	sidB, _, _ := st.Login("admin", "机械2451", "02", "李四")
	sidC, _, _ := st.Login("admin", "机械2451", "03", "王五")
	sidD, _, _ := st.Login("admin", "数控2301", "04", "赵六")

	r := st.rooms["admin"]
	eidA := r.Students[sidA].EID
	eidB := r.Students[sidB].EID
	eidD := r.Students[sidD].EID
	if eidA == "" || eidB == "" || eidA == eidB || eidA == sidA || eidD == "" {
		t.Fatalf("EID 分配不对: %q %q %q", eidA, eidB, eidD)
	}

	// 尚未评价：状态为空、peer 列表是同班其他人（2 人），不含自己或别班。
	emptyState, err := st.EvalState("admin", sidA)
	if err != nil {
		t.Fatal(err)
	}
	if emptyState.Result.Ready || emptyState.ReceivedPeerCount != 0 || len(emptyState.Peers) != 2 {
		t.Fatalf("空状态不对: %+v", emptyState)
	}
	for _, p := range emptyState.Peers {
		if p.EID == eidA || p.EID == eidD {
			t.Fatalf("peer 列表混进了自己或别班: %+v", p)
		}
	}

	self := []int{13, 24, 23, 18, 13}
	teacher := []int{12, 25, 23, 19, 14}
	p1 := []int{11, 20, 20, 15, 11}
	p2 := []int{15, 22, 25, 17, 15}
	if err := st.SetSelfEval("admin", sidA, self); err != nil {
		t.Fatalf("SetSelfEval: %v", err)
	}
	if err := st.SetPeerEval("admin", sidB, eidA, p1); err != nil {
		t.Fatalf("SetPeerEval B: %v", err)
	}
	// 同一人改分：覆盖而不是多一份。
	if err := st.SetPeerEval("admin", sidB, eidA, p1); err != nil {
		t.Fatalf("SetPeerEval B overwrite: %v", err)
	}
	if err := st.SetPeerEval("admin", sidC, eidA, p2); err != nil {
		t.Fatalf("SetPeerEval C: %v", err)
	}
	if err := st.SetPeerEval("admin", sidD, eidA, p1); !errors.Is(err, ErrBadEvalTarget) {
		t.Fatalf("别班互评应 ErrBadEvalTarget，实际 %v", err)
	}
	if err := st.SetPeerEval("admin", sidA, eidA, p1); !errors.Is(err, ErrBadEvalTarget) {
		t.Fatalf("给自己互评应 ErrBadEvalTarget，实际 %v", err)
	}
	if err := st.SetPeerEval("admin", sidB, "no-such-eid", p1); !errors.Is(err, ErrUnknownEvalTarget) {
		t.Fatalf("未知目标应 ErrUnknownEvalTarget，实际 %v", err)
	}
	if err := st.SetTeacherEval("admin", eidA, teacher); err != nil {
		t.Fatalf("SetTeacherEval: %v", err)
	}
	if err := st.SetTeacherEval("admin", eidA, []int{99, 0, 0, 0, 0}); !errors.Is(err, ErrBadEvalScores) {
		t.Fatalf("越界师评应 ErrBadEvalScores，实际 %v", err)
	}

	stateB, err := st.EvalState("admin", sidB)
	if err != nil {
		t.Fatal(err)
	}
	var bToA *EvalPeerView
	for i := range stateB.Peers {
		if stateB.Peers[i].EID == eidA {
			bToA = &stateB.Peers[i]
		}
	}
	if bToA == nil || !evalIntsEqual(bToA.MyScores, p1) {
		t.Fatalf("B 评价页看不到自己给 A 的互评: %+v", stateB.Peers)
	}
	state, err := st.EvalState("admin", sidA)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Result.Ready || state.Result.Total == nil || state.ReceivedPeerCount != 2 {
		t.Fatalf("评价状态应 ready 且有 2 份互评: %+v", state)
	}
	evalNear(t, "store total", *state.Result.Total, 91.1)
	if !evalIntsEqual(state.SelfScores, self) || !evalIntsEqual(state.Result.TeacherScores, teacher) {
		t.Fatalf("原始分不一致: %+v", state)
	}
	wantW := []float64{12.4, 24.0, 22.9, 18.2, 13.6}
	for i := range wantW {
		evalNear(t, "store weighted", state.Result.Weighted[i], wantW[i])
	}

	// Board 带 eid 和 evaluation。
	board := st.Board("admin")
	var bs *BoardStudent
	for i := range board.Students {
		if board.Students[i].SID == sidA {
			bs = &board.Students[i]
		}
	}
	if bs == nil || bs.EID != eidA || !bs.Evaluation.Ready || bs.Evaluation.Total == nil {
		t.Fatalf("Board 评价数据不对: %+v", bs)
	}
	evalNear(t, "board total", *bs.Evaluation.Total, 91.1)
	if board.Finished != 0 {
		t.Fatalf("评价不应被算进 finished，实际 %d", board.Finished)
	}

	// 落盘 -> 关闭 -> 重开仍能读回。
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	state2, err := st2.EvalState("admin", sidA)
	if err != nil || state2.Result.Total == nil {
		t.Fatalf("重开后评价丢了: %v %+v", err, state2)
	}
	evalNear(t, "reloaded total", *state2.Result.Total, 91.1)

	// 清空会把评价一起清掉。
	if err := st2.SetReadTarget("admin", 10); err != nil {
		t.Fatal(err)
	}
	if err := st2.Reset("admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.EvalState("admin", sidA); !errors.Is(err, ErrUnknownSID) {
		t.Fatalf("Reset 后旧 sid 应 ErrUnknownSID，实际 %v", err)
	}
	if st2.Board("admin").Count != 0 || st2.ReadTarget("admin") != 10 {
		t.Fatalf("Reset 后应清学生且保留题量")
	}
}

func TestEvalCoreProgressUnaffected(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	sidA, _, _ := st.Login("admin", "机械2451", "01", "张三")
	sidB, _, _ := st.Login("admin", "机械2451", "02", "李四")
	eidA := st.rooms["admin"].Students[sidA].EID
	_, err := st.Report("admin", sidA, &Progress{Pre: true, Video: true, Struct: true, Zero: true, Read: true}, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if b := st.Board("admin"); b.Finished != 1 {
		t.Fatalf("核心进度完成后 finished 应为 1，实际 %d", b.Finished)
	}
	// 评价全部齐全后，finished/Done 仍只看原有五项。
	if err := st.SetSelfEval("admin", sidA, []int{15, 25, 25, 20, 15}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPeerEval("admin", sidB, eidA, []int{15, 25, 25, 20, 15}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTeacherEval("admin", eidA, []int{15, 25, 25, 20, 15}); err != nil {
		t.Fatal(err)
	}
	b := st.Board("admin")
	var a, bStu *BoardStudent
	for i := range b.Students {
		if b.Students[i].SID == sidA {
			a = &b.Students[i]
		}
		if b.Students[i].SID == sidB {
			bStu = &b.Students[i]
		}
	}
	if b.Finished != 1 || a == nil || a.Done != 5 || !a.Evaluation.Ready {
		t.Fatalf("评价后核心 finished/Done 不应改变: finished=%d a=%+v", b.Finished, a)
	}
	if bStu == nil || bStu.Done != 0 {
		t.Fatalf("B 核心完成数不应变: %+v", bStu)
	}
}

func TestEvalSnapshotDeepCopy(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	sidA, _, _ := st.Login("admin", "机械2451", "01", "张三")
	sidB, _, _ := st.Login("admin", "机械2451", "02", "李四")
	eidA := st.rooms["admin"].Students[sidA].EID
	pold := []int{10, 10, 10, 10, 10}
	pnew := []int{15, 20, 20, 15, 10}
	if err := st.SetPeerEval("admin", sidB, eidA, pold); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	snap := st.snapshotLocked()
	st.mu.Unlock()
	oldPeers := snap.Rooms["admin"].Students[sidA].Evaluation.Peers
	if len(oldPeers) != 1 || !evalIntsEqual(oldPeers[sidB].Scores, pold) {
		t.Fatalf("快照没有原分数: %+v", oldPeers)
	}
	if err := st.SetPeerEval("admin", sidB, eidA, pnew); err != nil {
		t.Fatal(err)
	}
	if !evalIntsEqual(oldPeers[sidB].Scores, pold) {
		t.Fatalf("修改新状态污染了旧快照: %v", oldPeers[sidB].Scores)
	}
	state, _ := st.EvalState("admin", sidA)
	want := []float64{15, 20, 20, 15, 10}
	for i := range want {
		evalNear(t, "new peer avg", state.Result.PeerAvg[i], want[i])
	}
}

func TestEvalMigrationFromV4PreservesReadTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	old := fileData{
		Version: 4,
		Users: map[string]*User{
			"admin": {Username: "admin", Pass: "x", Role: RoleOwner},
		},
		Rooms: map[string]*Room{
			"admin": {
				Students: map[string]*Student{
					"AAA111": {SID: "AAA111", No: "01", Name: "张三", Class: "机械2451", Reasons: map[string]int{}},
					"BBB222": {SID: "BBB222", No: "02", Name: "李四", Class: "机械2451", Reasons: map[string]int{}},
				},
				ReadTarget: 10,
			},
		},
	}
	buf, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.ReadTarget("admin") != 10 {
		t.Fatalf("v4 的 read_target=10 被重置了: %d", st.ReadTarget("admin"))
	}
	e1 := st.rooms["admin"].Students["AAA111"].EID
	e2 := st.rooms["admin"].Students["BBB222"].EID
	if e1 == "" || e2 == "" || e1 == e2 {
		t.Fatalf("老学生没有补到唯一 EID: %q %q", e1, e2)
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	st.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved fileData
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Version != fileVersion {
		t.Fatalf("新落盘版本 = %d，期望 %d", saved.Version, fileVersion)
	}
	if saved.Rooms["admin"].ReadTarget != 10 || saved.Rooms["admin"].Students["AAA111"].EID != e1 {
		t.Fatalf("v5 落盘丢了题量/EID: %+v", saved.Rooms["admin"])
	}
}

/* ---------------- API 测试辅助 ---------------- */

func evalTestLoginStudent(t *testing.T, ts *httptest.Server, teacher, cls, no, name string) string {
	t.Helper()
	code, body := call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": teacher, "cls": cls, "no": no, "name": name,
	})
	if code != 200 || body["ok"] != true {
		t.Fatalf("学生登录失败: %d %v", code, body)
	}
	sid, _ := body["sid"].(string)
	if sid == "" {
		t.Fatalf("学生登录没拿到 sid: %v", body)
	}
	return sid
}

func evalTestState(t *testing.T, ts *httptest.Server, teacher, sid string) map[string]any {
	t.Helper()
	code, body := call(t, ts, "POST", "/api/eval/state", "", map[string]any{
		"teacher": teacher, "sid": sid,
	})
	if code != 200 || body["ok"] != true {
		t.Fatalf("取评价状态失败: %d %v", code, body)
	}
	return body
}

func evalTestEID(t *testing.T, state map[string]any) string {
	t.Helper()
	me, _ := state["me"].(map[string]any)
	eid, _ := me["eid"].(string)
	if eid == "" {
		t.Fatalf("state 里没有 me.eid: %v", state)
	}
	return eid
}

func TestEvalAPIRubricValidationAndAuth(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)

	// rubric 是公开的，返回五项和正确权重。
	code, body := call(t, ts, "GET", "/api/eval/rubric", "", nil)
	if code != 200 || body["ok"] != true {
		t.Fatalf("rubric: %d %v", code, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 5 {
		t.Fatalf("rubric items 长度 = %d", len(items))
	}
	wantMax := []float64{15, 25, 25, 20, 15}
	for i, it := range items {
		m := it.(map[string]any)
		if m["max"].(float64) != wantMax[i] || m["key"] == "" || m["title"] == "" || m["rule"] == "" {
			t.Fatalf("rubric 第 %d 项不对: %v", i, m)
		}
	}
	weights, _ := body["weights"].(map[string]any)
	evalNear(t, "weight self", weights["self"].(float64), 0.20)
	evalNear(t, "weight peer", weights["peer"].(float64), 0.20)
	evalNear(t, "weight teacher", weights["teacher"].(float64), 0.60)

	sidA := evalTestLoginStudent(t, ts, "admin", "机械2451", "01", "甲")
	sidB := evalTestLoginStudent(t, ts, "admin", "机械2451", "02", "乙")
	sidD := evalTestLoginStudent(t, ts, "admin", "数控2301", "04", "丁")
	stA := evalTestState(t, ts, "admin", sidA)
	stB := evalTestState(t, ts, "admin", sidB)
	eidA := evalTestEID(t, stA)
	_ = evalTestEID(t, evalTestState(t, ts, "admin", sidD))

	// 从 board 找异班学生的 eid。
	boardCode, boardBody := call(t, ts, "GET", "/api/board", adminTok, nil)
	if boardCode != 200 {
		t.Fatalf("board: %d", boardCode)
	}
	var eidDifferentClass string
	for _, item := range boardBody["students"].([]any) {
		sm := item.(map[string]any)
		if sm["name"] == "丁" {
			eidDifferentClass, _ = sm["eid"].(string)
		}
	}
	if eidDifferentClass == "" || eidDifferentClass == eidA {
		t.Fatalf("没找到异班学生的 eid: %q", eidDifferentClass)
	}
	// state 的 peers 不带对方 sid。
	peerList, _ := stB["peers"].([]any)
	if len(peerList) == 0 {
		t.Fatalf("同班 B 的 peer 列表不应为空: %v", stB)
	}
	for _, pv := range peerList {
		pm := pv.(map[string]any)
		if _, has := pm["sid"]; has {
			t.Fatalf("peer 泄露了 sid: %v", pm)
		}
	}
	if eidA == sidA {
		t.Fatalf("EID 不应等于 sid")
	}

	// 非法评分 -> 400 bad_eval_scores。
	badScores := [][]int{{}, {0, 0, 0, 0}, {0, 0, 0, 0, 0, 0}, {-1, 0, 0, 0, 0}, {16, 0, 0, 0, 0}}
	for _, scores := range badScores {
		code, body := call(t, ts, "POST", "/api/eval/self", "", map[string]any{"teacher": "admin", "sid": sidA, "scores": scores})
		if code != 400 || body["error"] != "bad_eval_scores" {
			t.Fatalf("非法分 %v 应 400 bad_eval_scores，实际 %d %v", scores, code, body)
		}
	}
	code, _ = call(t, ts, "POST", "/api/eval/self", "", map[string]any{"teacher": "admin", "sid": sidA, "scores": []any{0.5, 0, 0, 0, 0}})
	if code != 400 {
		t.Fatalf("小数分数应 400，实际 %d", code)
	}

	// 合法自评后 state 能读回。
	zero := []int{0, 0, 0, 0, 0}
	code, body = call(t, ts, "POST", "/api/eval/self", "", map[string]any{"teacher": "admin", "sid": sidA, "scores": zero})
	if code != 200 || body["ok"] != true {
		t.Fatalf("合法自评失败: %d %v", code, body)
	}
	stA = evalTestState(t, ts, "admin", sidA)
	if stA["self_scores"] == nil || !evalIntsEqual(toInts(stA["self_scores"]), zero) {
		t.Fatalf("自评没保存: %v", stA)
	}

	// 给自己互评 -> 400 bad_eval_target；异班 -> 400 bad_eval_target；未知 -> 404 unknown_target。
	code, body = call(t, ts, "POST", "/api/eval/peer", "", map[string]any{"teacher": "admin", "sid": sidA, "target_eid": eidA, "scores": zero})
	if code != 400 || body["error"] != "bad_eval_target" {
		t.Fatalf("给自己互评: %d %v", code, body)
	}
	code, body = call(t, ts, "POST", "/api/eval/peer", "", map[string]any{"teacher": "admin", "sid": sidA, "target_eid": eidDifferentClass, "scores": zero})
	if code != 400 || body["error"] != "bad_eval_target" {
		t.Fatalf("异班互评: %d %v", code, body)
	}
	code, body = call(t, ts, "POST", "/api/eval/peer", "", map[string]any{"teacher": "admin", "sid": sidA, "target_eid": "NOPE0000", "scores": zero})
	if code != 404 || body["error"] != "unknown_target" {
		t.Fatalf("未知目标: %d %v", code, body)
	}

	// 师评必须 Bearer token；未知老师 / 未知 sid 的错误也正确。
	code, _ = call(t, ts, "POST", "/api/eval/teacher", "", map[string]any{"target_eid": eidA, "scores": zero})
	if code != 401 {
		t.Fatalf("无 token 的师评应 401，实际 %d", code)
	}
	code, _ = call(t, ts, "POST", "/api/eval/teacher", "fake-token", map[string]any{"target_eid": eidA, "scores": zero})
	if code != 401 {
		t.Fatalf("假 token 的师评应 401，实际 %d", code)
	}
	code, body = call(t, ts, "POST", "/api/eval/teacher", adminTok, map[string]any{"target_eid": eidA, "scores": []int{99, 0, 0, 0, 0}})
	if code != 400 || body["error"] != "bad_eval_scores" {
		t.Fatalf("越界师评: %d %v", code, body)
	}
	code, body = call(t, ts, "POST", "/api/eval/state", "", map[string]any{"teacher": "nobody", "sid": sidA})
	if code != 404 || body["error"] != "unknown_teacher" {
		t.Fatalf("未知老师 state: %d %v", code, body)
	}
	code, body = call(t, ts, "POST", "/api/eval/state", "", map[string]any{"teacher": "admin", "sid": "NOSUCHSID"})
	if code != 404 || body["error"] != "unknown_sid" {
		t.Fatalf("未知 sid state: %d %v", code, body)
	}

	// 另一个老师不能评 admin 房间的学生。
	code, body = call(t, ts, "POST", "/api/users", adminTok, map[string]any{"username": "t1", "password": "teacher12345"})
	if code != 200 {
		t.Fatalf("建老师失败: %d %v", code, body)
	}
	t1Tok := loginAs(t, ts, "t1", "teacher12345")
	code, body = call(t, ts, "POST", "/api/eval/teacher", t1Tok, map[string]any{"target_eid": eidA, "scores": zero})
	if code != 404 || body["error"] != "unknown_target" {
		t.Fatalf("跨老师师评应 404 unknown_target: %d %v", code, body)
	}
	code, boardT1 := call(t, ts, "GET", "/api/board", t1Tok, nil)
	if code != 200 || boardT1["count"].(float64) != 0 {
		t.Fatalf("t1 不应看到 admin 学生: %d %v", code, boardT1)
	}
}

func toInts(v any) []int {
	arr, _ := v.([]any)
	out := make([]int, 0, len(arr))
	for _, x := range arr {
		out = append(out, int(x.(float64)))
	}
	return out
}

func TestEvalAPIFullFlowBoardCSV(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)
	sidA := evalTestLoginStudent(t, ts, "admin", "机械2451", "01", "张三")
	sidB := evalTestLoginStudent(t, ts, "admin", "机械2451", "02", "李四")
	sidC := evalTestLoginStudent(t, ts, "admin", "机械2451", "03", "王五")
	eidA := evalTestEID(t, evalTestState(t, ts, "admin", sidA))

	self := []int{13, 24, 23, 18, 13}
	p1 := []int{11, 20, 20, 15, 11}
	p2 := []int{15, 22, 25, 17, 15}
	teacher := []int{12, 25, 23, 19, 14}
	mustOK := func(label string, code int, body map[string]any) {
		t.Helper()
		if code != 200 || body["ok"] != true {
			t.Fatalf("%s 失败: %d %v", label, code, body)
		}
	}
	code, body := call(t, ts, "POST", "/api/eval/self", "", map[string]any{"teacher": "admin", "sid": sidA, "scores": self})
	mustOK("自评", code, body)
	code, body = call(t, ts, "POST", "/api/eval/peer", "", map[string]any{"teacher": "admin", "sid": sidB, "target_eid": eidA, "scores": p1})
	mustOK("互评 B", code, body)
	code, body = call(t, ts, "POST", "/api/eval/peer", "", map[string]any{"teacher": "admin", "sid": sidC, "target_eid": eidA, "scores": p2})
	mustOK("互评 C", code, body)
	code, body = call(t, ts, "POST", "/api/eval/teacher", adminTok, map[string]any{"target_eid": eidA, "scores": teacher})
	mustOK("师评", code, body)

	stA := evalTestState(t, ts, "admin", sidA)
	if int(stA["received_peer_count"].(float64)) != 2 || stA["teacher_done"] != true {
		t.Fatalf("final state 状态不对: %v", stA)
	}
	res, _ := stA["result"].(map[string]any)
	if res["ready"] != true || res["total"] == nil {
		t.Fatalf("应该 ready: %v", res)
	}
	evalNear(t, "state total", res["total"].(float64), 91.1)
	wantW := []float64{12.4, 24.0, 22.9, 18.2, 13.6}
	weightedRaw := res["weighted"].([]any)
	for i, want := range wantW {
		evalNear(t, "state weighted", weightedRaw[i].(float64), want)
	}

	// Board 每个学生带 eid + evaluation。
	code, bb := call(t, ts, "GET", "/api/board", adminTok, nil)
	if code != 200 || bb["ok"] != true {
		t.Fatalf("board: %d %v", code, bb)
	}
	var target map[string]any
	for _, raw := range bb["students"].([]any) {
		sm := raw.(map[string]any)
		if sm["sid"] == sidA {
			target = sm
		}
	}
	if target == nil || target["eid"] != eidA {
		t.Fatalf("board 没带上正确的 eid: %v", target)
	}
	ev := target["evaluation"].(map[string]any)
	if ev["ready"] != true || ev["total"].(float64) != 91.1 {
		t.Fatalf("board evaluation 不对: %v", ev)
	}

	// CSV 追加 9 列，数值和分数一致。
	req, _ := http.NewRequest("GET", ts.URL+"/api/export.csv", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	text := string(mustReadAll(t, resp.Body))
	resp.Body.Close()
	if !strings.Contains(text, "评价自评,评价互评份数,评价师评,评价实得分_前期准备,评价实得分_零位校对,评价实得分_实操过程,评价实得分_记录判定,评价实得分_7S,评价总分") {
		t.Fatalf("CSV 缺新增表头: %s", text)
	}
	if !strings.Contains(text, ",已交,2,已交,12.40,24.00,22.90,18.20,13.60,91.10") {
		t.Fatalf("CSV 评价列数值不对: %s", text)
	}

	// 清空后旧 sid 失效。
	code, body = call(t, ts, "POST", "/api/reset", adminTok, map[string]any{})
	if code != 200 {
		t.Fatalf("reset: %d %v", code, body)
	}
	code, body = call(t, ts, "POST", "/api/eval/state", "", map[string]any{"teacher": "admin", "sid": sidA})
	if code != 404 || body["error"] != "unknown_sid" {
		t.Fatalf("reset 后旧 sid 应 404 unknown_sid: %d %v", code, body)
	}
}
