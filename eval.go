package main

import (
	"errors"
	"sort"
)

// 评价权重严格照 评价表(1).xlsx 的 G 列公式：D*0.2 + E*0.2 + F*0.6。
const (
	evalSelfWeight    = 0.20
	evalPeerWeight    = 0.20
	evalTeacherWeight = 0.60
)

var (
	// ErrBadEvalScores 评分数组长度不对、越界或不是整数。
	ErrBadEvalScores = errors.New("bad eval scores")
	// ErrUnknownEvalTarget 评价目标不在当前老师的房间里（或不存在）。
	ErrUnknownEvalTarget = errors.New("unknown eval target")
	// ErrBadEvalTarget 互评目标不合法（例如同班之外的 target、或给自己互评）。
	ErrBadEvalTarget = errors.New("bad eval target")
)

// EvalItem 是评价表里的一个一级评价项目。
type EvalItem struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Max   int    `json:"max"`
	Rule  string `json:"rule"`
}

type EvalWeights struct {
	Self    float64 `json:"self"`
	Peer    float64 `json:"peer"`
	Teacher float64 `json:"teacher"`
}

type EvalRubric struct {
	Weights EvalWeights `json:"weights"`
	Items   []EvalItem  `json:"items"`
}

// EvalSheet 是一个评价人对某个学生的一组原始分（顺序同 evalItems）。
type EvalSheet struct {
	Scores []int `json:"scores"`
	At     int64 `json:"at"`
}

// StudentEval 是某个学生收到的全部评价。Peers 的 key 是评价人的 SID（只留在服务端）。
type StudentEval struct {
	Self    *EvalSheet            `json:"self,omitempty"`
	Peers   map[string]*EvalSheet `json:"peers,omitempty"`
	Teacher *EvalSheet            `json:"teacher,omitempty"`
}

// EvalView 是服务端算好的对外展示结构；缺失来源的字段为 null，不出分时 weighted/total 也是 null。
type EvalView struct {
	SelfScores    []int     `json:"self_scores"`
	PeerCount     int       `json:"peer_count"`
	PeerAvg       []float64 `json:"peer_avg"`
	TeacherScores []int     `json:"teacher_scores"`
	Weighted      []float64 `json:"weighted"`
	Total         *float64  `json:"total"`
	Ready         bool      `json:"ready"`
}

type EvalMe struct {
	Name  string `json:"name"`
	Class string `json:"cls"`
	No    string `json:"no,omitempty"`
	EID   string `json:"eid"`
}

// EvalPeerView 是学生互评名单里的一个同班同学；不包含对方 SID，避免会话标识泄露。
type EvalPeerView struct {
	EID      string `json:"eid"`
	Name     string `json:"name"`
	Class    string `json:"cls"`
	No       string `json:"no,omitempty"`
	MyScores []int  `json:"my_scores"`
}

type StudentEvalState struct {
	Me                EvalMe         `json:"me"`
	SelfScores        []int          `json:"self_scores"`
	ReceivedPeerCount int            `json:"received_peer_count"`
	TeacherDone       bool           `json:"teacher_done"`
	Peers             []EvalPeerView `json:"peers"`
	Result            EvalView       `json:"result"`
}

// evalItems 逐字取自 评价表(1).xlsx 的 A2:C6（评分细则只用于展示，不拆成子项输入）。
var evalItems = []EvalItem{
	{Key: "prep", Title: "一、测量前期准备", Max: 15, Rule: "1. 读懂图纸，准确说出孔径基本尺寸、上下偏差（5 分）；\n2. 清洁被测孔、内径百分表测头，检查百分表灵活性（5 分）；\n3. 正确选配测头、安装百分表，保证合适预压量（5 分）。不符合要求酌情扣分，未做不得分。"},
	{Key: "zero", Title: "二、零位校对（重点）", Max: 25, Rule: "1. 用外径千分尺准确设定基准尺寸 30.000 mm（8 分）；\n2. 摆动表杆找到拐点（最大示值）再调零（10 分，不会摆动找拐点本项大幅扣分）；\n3. 复校零位，锁紧表盘（7 分）。"},
	{Key: "process", Title: "三、测量实操过程", Max: 25, Rule: "1. 测点布置合理：选取 3 个轴向截面，每个截面 2 个垂直方向，共 6 组数据（10 分，测点不足酌情扣分）；\n2. 测量手法规范，平稳放入表杆，摆动表杆读取正确示值（10 分，不摆动、强行挤压测头重扣）；\n3. 操作文明，无磕碰、野蛮操作（5 分）。"},
	{Key: "record", Title: "四、数据记录与合格判定", Max: 20, Rule: "1. 规范填写 6 组实测数据，记录工整无随意涂改（8 分）；\n2. 正确计算孔径平均值（6 分）；\n3. 对照图纸公差，正确判定工件合格 / 不合格（6 分，判定错误该项不得分）。"},
	{Key: "care", Title: "五、量具保养、安全与职业素养（7S）", Max: 15, Rule: "1. 测量结束擦拭清洁量具，规范放回量具盒（6 分）；\n2. 整理工位、工件摆放整齐，落实实训室 7S 管理（5 分）；\n3. 遵守实训安全规范，小组分工协作有序（4 分）。"},
}

func evalRubric() EvalRubric {
	return EvalRubric{
		Weights: EvalWeights{Self: evalSelfWeight, Peer: evalPeerWeight, Teacher: evalTeacherWeight},
		Items:   append([]EvalItem(nil), evalItems...),
	}
}

func validateEvalScores(scores []int) error {
	if len(scores) != len(evalItems) {
		return ErrBadEvalScores
	}
	for i, v := range scores {
		if v < 0 || v > evalItems[i].Max {
			return ErrBadEvalScores
		}
	}
	return nil
}

func cloneEvalSheet(in *EvalSheet) *EvalSheet {
	if in == nil {
		return nil
	}
	return &EvalSheet{Scores: append([]int(nil), in.Scores...), At: in.At}
}

func cloneStudentEval(in *StudentEval) *StudentEval {
	if in == nil {
		return nil
	}
	out := &StudentEval{
		Self:    cloneEvalSheet(in.Self),
		Teacher: cloneEvalSheet(in.Teacher),
		Peers:   make(map[string]*EvalSheet, len(in.Peers)),
	}
	for sid, sheet := range in.Peers {
		out.Peers[sid] = cloneEvalSheet(sheet)
	}
	return out
}

func evalSheetValid(sheet *EvalSheet) bool {
	return sheet != nil && validateEvalScores(sheet.Scores) == nil
}

// buildEvalView 从原始评分算出展示结构。评分只在三边齐全时产生（权重照评价表逐项乘）。
func buildEvalView(ev *StudentEval) EvalView {
	view := EvalView{}
	if ev == nil {
		return view
	}
	if evalSheetValid(ev.Self) {
		view.SelfScores = append([]int(nil), ev.Self.Scores...)
	}
	if evalSheetValid(ev.Teacher) {
		view.TeacherScores = append([]int(nil), ev.Teacher.Scores...)
	}

	sums := make([]int64, len(evalItems))
	count := 0
	for _, sheet := range ev.Peers {
		if !evalSheetValid(sheet) {
			continue
		}
		count++
		for i, v := range sheet.Scores {
			sums[i] += int64(v)
		}
	}
	view.PeerCount = count
	if count == 0 {
		return view
	}
	avg := make([]float64, len(evalItems))
	for i := range avg {
		avg[i] = float64(sums[i]) / float64(count)
	}
	view.PeerAvg = avg

	if len(view.SelfScores) == len(evalItems) && len(view.TeacherScores) == len(evalItems) {
		// 用整数分子做精确的两位小数，避免 17.925 这种中点被 binary64 舍成 17.92。
		// 单项分 = self/5 + (peerSum/n)/5 + 3*teacher/5
		//        = (n*(self+3*teacher) + peerSum) / (5n)。
		// 分（cents）用 half-up：floor((200*num + den) / (2*den))。
		n := int64(count)
		w := make([]float64, len(evalItems))
		totalCents := int64(0)
		for i := range evalItems {
			num := n*(int64(view.SelfScores[i])+3*int64(view.TeacherScores[i])) + sums[i]
			den := 5 * n
			cents := (200*num + den) / (2 * den)
			w[i] = float64(cents) / 100
			totalCents += cents
		}
		total := float64(totalCents) / 100
		view.Weighted = w
		view.Total = &total
		view.Ready = true
	}
	return view
}

// sortEvalPeers 按学号、姓名、EID 排，给学生端一个稳定名单。
func sortEvalPeers(peers []EvalPeerView) {
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].No != peers[j].No {
			return peers[i].No < peers[j].No
		}
		if peers[i].Name != peers[j].Name {
			return peers[i].Name < peers[j].Name
		}
		return peers[i].EID < peers[j].EID
	})
}
