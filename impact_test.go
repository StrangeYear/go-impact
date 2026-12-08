package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestImpactSymbolPrecision(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod":      "module example.com/app\n\ngo 1.27\n",
		".testignore": "example.com/app/internal/enums\nexample.com/app/internal/model\n",
		"internal/enums/enums.go": `package enums

type Status string

const (
	StatusActive Status = "active"
)

type OrderKind string

const (
	OrderKindNormal OrderKind = "normal"
)
`,
		"internal/model/model.go": `package model

import "example.com/app/internal/enums"

type User struct {
	ID     int64
	Status enums.Status
}

type Order struct {
	ID   int64
	Kind enums.OrderKind
}
`,
		"internal/svc/svc.go": `package svc

import "example.com/app/internal/model"

type UserService interface {
	FetchUser(id int64) model.User
}

type OrderService interface {
	FetchOrder(id int64) model.Order
}
`,
		"internal/user/user.go": `package user

import (
	"example.com/app/internal/enums"
	"example.com/app/internal/model"
)

func CheckStatus(u model.User) bool {
	switch u.Status {
	case enums.StatusActive:
		return true
	default:
		return false
	}
}
`,
		"internal/user/user_test.go": `package user

import (
	"testing"

	"example.com/app/internal/enums"
	"example.com/app/internal/model"
)

func TestCheckStatus(t *testing.T) {
	_ = CheckStatus(model.User{Status: enums.StatusActive})
}
`,
		"internal/order/order.go": `package order

import (
	"example.com/app/internal/enums"
	"example.com/app/internal/model"
)

func CheckOrder(o model.Order) bool {
	switch o.Kind {
	case enums.OrderKindNormal:
		return true
	default:
		return false
	}
}
`,
		"internal/order/order_test.go": `package order

import (
	"testing"

	"example.com/app/internal/enums"
	"example.com/app/internal/model"
)

func TestCheckOrder(t *testing.T) {
	_ = CheckOrder(model.Order{Kind: enums.OrderKindNormal})
}
`,
		"internal/consumer/consumer.go": `package consumer

import "example.com/app/internal/svc"

func CallUser(s svc.UserService) int64 {
	return s.FetchUser(1).ID
}
`,
		"internal/consumer/consumer_test.go": `package consumer

import "testing"

func TestCallUser(t *testing.T) {}
`,
	})

	t.Run("comment only edit selects zero test packages", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/enums/enums.go", `package enums

// Status 表示状态。
type Status string

const (
	StatusActive Status = "active"
)

type OrderKind string

const (
	OrderKindNormal OrderKind = "normal"
)
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact failed: %v", err)
		}
		assertEqualSlice(t, nil, got)
	})

	t.Run("adding enum constant targets only referencing package and exhaustive lint", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/enums/enums.go", `package enums

type Status string

const (
	StatusActive Status = "active"
)

type OrderKind string

const (
	OrderKindNormal OrderKind = "normal"
	OrderKindVIP    OrderKind = "vip"
)
`)
		testPkgs, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact test failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/order"}, testPkgs)

		downstreamPkgs, err := runImpact(repo, "HEAD", modeLintDownstream, false, false)
		if err != nil {
			t.Fatalf("runImpact downstream failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/enums", "./internal/model", "./internal/order", "./internal/svc"}, downstreamPkgs)

		lintPkgs, err := runImpact(repo, "HEAD", modeLint, false, false)
		if err != nil {
			t.Fatalf("runImpact lint failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/enums"}, lintPkgs)
	})

	t.Run("modifying test file only selects its own package", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/user/user_test.go", `package user

import (
	"testing"

	"example.com/app/internal/enums"
	"example.com/app/internal/model"
)

func TestCheckStatus(t *testing.T) {
	if !CheckStatus(model.User{Status: enums.StatusActive}) {
		t.Fatal("expected active")
	}
}
`)
		testPkgs, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact test failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/user"}, testPkgs)
	})

	t.Run("changing interface method affects only its caller not unrelated interface users", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/svc/svc.go", `package svc

import "example.com/app/internal/model"

type UserService interface {
	FetchUser(id int64) model.User
	ExtraUserMethod()
}

type OrderService interface {
	FetchOrder(id int64) model.Order
}
`)
		testPkgs, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact test failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/consumer"}, testPkgs)
	})

	t.Run("boot_enums JSON diff targets only changed enum key", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/boot/boot_enums.go", `package boot

import "example.com/app/internal/enums"

func init() {
	_ = enums.StatusActive
	setEnums(`+"`"+`{"example.com/app/internal/enums.Status":[{"value":"active"}]}`+"`"+`)
}
func setEnums(string) {}
`)
		// Commit initial boot_enums.go.
		gitRun(t, repo, "add", ".")
		gitRun(t, repo, "commit", "-m", "add boot_enums")

		writeRepoFile(t, repo, "internal/boot/boot_enums.go", `package boot

import "example.com/app/internal/enums"

func init() {
	_ = enums.StatusActive
	setEnums(`+"`"+`{"example.com/app/internal/enums.Status":[{"value":"active"}],"example.com/app/internal/enums.OrderKind":[{"value":"normal"}]}`+"`"+`)
}
func setEnums(string) {}
`)
		// Patch boot_enums helper to match gtag.SetGlobalEnums signature.
		writeRepoFile(t, repo, "internal/boot/boot_enums.go", `package boot

type gtagStub struct{}
var gtag gtagStub
func (gtagStub) SetGlobalEnums(string) {}

func init() {
	gtag.SetGlobalEnums(`+"`"+`{"example.com/app/internal/enums.Status":[{"value":"active"}]}`+"`"+`)
}
`)
		gitRun(t, repo, "add", ".")
		gitRun(t, repo, "commit", "-m", "use SetGlobalEnums")

		writeRepoFile(t, repo, "internal/boot/boot_enums.go", `package boot

type gtagStub struct{}
var gtag gtagStub
func (gtagStub) SetGlobalEnums(string) {}

func init() {
	gtag.SetGlobalEnums(`+"`"+`{"example.com/app/internal/enums.Status":[{"value":"active"}],"example.com/app/internal/enums.OrderKind":[{"value":"normal"}]}`+"`"+`)
}
`)
		testPkgs, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact test failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/order"}, testPkgs)
	})
}

func TestExhaustiveTargetsUseExactEnumNames(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"internal/enums/enums.go": `package enums

type Report string

const (
	ReportDaily Report = "daily"
)

type ReportTable string

const (
	ReportTableUsers ReportTable = "users"
)
`,
		"internal/table/table.go": `package table

import "example.com/app/internal/enums"

func Name(t enums.ReportTable) string {
	switch t {
	case enums.ReportTableUsers:
		return "users"
	}
	return ""
}
`,
		"internal/daily/daily.go": `package daily

import "example.com/app/internal/enums"

func IsDaily(r enums.Report) bool { return r == enums.ReportDaily }
`,
	})
	writeRepoFile(t, repo, "internal/enums/enums.go", `package enums

type Report string

const (
	ReportDaily  Report = "daily"
	ReportWeekly Report = "weekly"
)

type ReportTable string

const (
	ReportTableUsers ReportTable = "users"
)
`)
	analysis, idx := analyzeTestRepo(t, repo)
	res := propagateImpact(idx, analysis, false)
	if _, ok := res.exhaustive["example.com/app/internal/table"]; ok {
		t.Fatal("ReportTable users must not be selected for a new Report constant")
	}
	if _, ok := res.exhaustive["example.com/app/internal/daily"]; !ok {
		t.Fatal("Report users must be selected for a new Report constant")
	}
	if _, ok := analysis.addedEnumConsts["ReportWeekly"]; !ok || len(analysis.addedEnumConsts) != 1 {
		t.Fatalf("expected only ReportWeekly to be added, got %v", analysis.addedEnumConsts)
	}
}

func TestKeepDownstreamIssue(t *testing.T) {
	added := map[string]struct{}{"ReportWeekly": {}}
	issue := func(linter, text string) lintIssue {
		return lintIssue{FromLinter: linter, Text: text}
	}
	cases := []struct {
		name  string
		issue lintIssue
		want  bool
	}{
		{"new constant in switch", issue("exhaustive", "missing cases in switch of type enums.Report: enums.ReportWeekly"), true},
		{"new constant in map", issue("exhaustive", "missing keys in map literal: enums.ReportMonthly, enums.ReportWeekly"), true},
		{"same-package enum", issue("exhaustive", "missing cases in expression switch: ReportWeekly"), true},
		{"historical constant", issue("exhaustive", "missing cases in expression switch: enums.ReportMonthly"), false},
		{"directive parse error", issue("exhaustive", "error parsing comment directives: args not allowed"), false},
		{"build error", issue("typecheck", "undefined: enums.ReportDaily"), true},
		{"other linter", issue("errcheck", "Error return value is not checked"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepDownstreamIssue(tc.issue, added); got != tc.want {
				t.Fatalf("keepDownstreamIssue(%q) = %v, want %v", tc.issue.Text, got, tc.want)
			}
		})
	}
}

func TestRenamedFileReportsOldPackage(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27\n",
		"internal/a/a.go": "package a\n\nfunc A() int { return 1 }\n",
		"internal/a/b.go": "package a\n\nfunc B() int { return 2 }\n",
		"internal/b/x.go": "package b\n",
	})
	gitRun(t, repo, "mv", "internal/a/b.go", "internal/b/b.go")
	writeRepoFile(t, repo, "internal/b/b.go", "package b\n\nfunc B() int { return 2 }\n")
	got, err := runImpact(repo, "HEAD", modeLint, false, false)
	if err != nil {
		t.Fatalf("runImpact lint failed: %v", err)
	}
	assertEqualSlice(t, []string{"./internal/a", "./internal/b"}, got)
}

func TestMemberPropagationScopedByOwnerType(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"internal/vo/vo.go": `package vo

type TaskItem struct {
	ErrorMessage string ` + "`json:\"error_message\" dc:\"旧错误说明\"`" + `
}

type TaskList struct {
	Items []TaskItem ` + "`json:\"items\"`" + `
}

type ExecItem struct {
	ErrorMessage string ` + "`json:\"error_message\" dc:\"执行错误\"`" + `
}
`,
		"internal/svc/svc.go": `package svc

import "example.com/app/internal/vo"

type TaskService interface {
	List() *vo.TaskList
}

type ExecService interface {
	Get() *vo.ExecItem
}
`,
		"internal/mocks/mocks.go": `package mocks

type CollectionAdmin struct{}

func NewCollectionAdmin() *CollectionAdmin { return &CollectionAdmin{} }
func (m *CollectionAdmin) UpdateSource()   {}

type SearchCatalog struct{}

func NewSearchCatalog() *SearchCatalog { return &SearchCatalog{} }
func (m *SearchCatalog) UpdateSource() {}
`,
		"internal/taskctrl/ctrl.go": `package taskctrl

import "example.com/app/internal/svc"

func Render(s svc.TaskService) any {
	return s.List()
}
`,
		"internal/taskctrl/ctrl_test.go": `package taskctrl

import (
	"testing"

	"example.com/app/internal/mocks"
)

func TestRender(t *testing.T) {
	mocks.NewCollectionAdmin().UpdateSource()
}
`,
		"internal/execpkg/exec.go": `package execpkg

import (
	"example.com/app/internal/svc"
	"example.com/app/internal/vo"
)

func ReadErr(s svc.ExecService) string {
	item := s.Get()
	var copyItem vo.ExecItem
	_ = copyItem
	return item.ErrorMessage
}
`,
		"internal/execpkg/exec_test.go": `package execpkg

import (
	"testing"

	"example.com/app/internal/mocks"
)

func TestReadErr(t *testing.T) {
	mocks.NewSearchCatalog().UpdateSource()
}
`,
	})

	t.Run("doc-only dc struct tag edit selects zero test packages", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/vo/vo.go", `package vo

type TaskItem struct {
	ErrorMessage string `+"`json:\"error_message\" dc:\"新错误说明\"`"+`
}

type TaskList struct {
	Items []TaskItem `+"`json:\"items\"`"+`
}

type ExecItem struct {
	ErrorMessage string `+"`json:\"error_message\" dc:\"执行错误\"`"+`
}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact test failed: %v", err)
		}
		assertEqualSlice(t, nil, got)
	})

	t.Run("struct field change targets wrapper caller without tainting unrelated same-named field", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/vo/vo.go", `package vo

type TaskItem struct {
	ErrorMessage string `+"`json:\"error_message\" dc:\"旧错误说明\"`"+`
	CancelReason string `+"`json:\"cancel_reason\" dc:\"取消原因\"`"+`
}

type TaskList struct {
	Items []TaskItem `+"`json:\"items\"`"+`
}

type ExecItem struct {
	ErrorMessage string `+"`json:\"error_message\" dc:\"执行错误\"`"+`
}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact test failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/taskctrl"}, got)
	})

	t.Run("same-named method change on one mock does not taint unrelated mock user", func(t *testing.T) {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/mocks/mocks.go", `package mocks

type CollectionAdmin struct{}

func NewCollectionAdmin() *CollectionAdmin { return &CollectionAdmin{} }
func (m *CollectionAdmin) UpdateSource() {
	_ = "updated"
}

type SearchCatalog struct{}

func NewSearchCatalog() *SearchCatalog { return &SearchCatalog{} }
func (m *SearchCatalog) UpdateSource() {}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact test failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/taskctrl"}, got)
	})
}

func TestDaoQueryAndEntityIsolationThroughTestDB(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"internal/model/entity/collection_tasks.gen.go": `package entity

type CollectionTask struct {
	ID           string ` + "`gorm:\"column:id\"`" + `
	ErrorMessage string ` + "`gorm:\"column:error_message\"`" + `
}
`,
		"internal/model/entity/executions.gen.go": `package entity

type Execution struct {
	ID           string ` + "`gorm:\"column:id\"`" + `
	ErrorMessage string ` + "`gorm:\"column:error_message\"`" + `
}
`,
		"internal/dao/query/collection_tasks.gen.go": `package query

import "example.com/app/internal/model/entity"

type collectionTask struct{}

func (collectionTask) Take() *entity.CollectionTask { return nil }
`,
		"internal/dao/query/executions.gen.go": `package query

import "example.com/app/internal/model/entity"

type execution struct{}

func (execution) Take() *entity.Execution { return nil }
`,
		"internal/dao/query/gen.go": `package query

type Query struct {
	CollectionTask collectionTask
	Execution      execution
}

func Use() *Query { return &Query{} }
`,
		"internal/testhelper/dbtest/dbtest.go": `package dbtest

import "example.com/app/internal/dao/query"

type TestDB struct {
	Query *query.Query
}

func New() *TestDB { return &TestDB{Query: query.Use()} }
`,
		"internal/logic/collection/collection_test.go": `package collection

import (
	"testing"

	"example.com/app/internal/testhelper/dbtest"
)

func TestTaskQuery(t *testing.T) {
	db := dbtest.New()
	_ = db.Query.CollectionTask.Take()
}
`,
		"internal/logic/execution/execution_test.go": `package execution

import (
	"testing"

	"example.com/app/internal/testhelper/dbtest"
)

func TestExecQuery(t *testing.T) {
	db := dbtest.New()
	item := db.Query.Execution.Take()
	_ = item.ErrorMessage
}
`,
	})

	writeRepoFile(t, repo, "internal/model/entity/collection_tasks.gen.go", `package entity

type CollectionTask struct {
	ID           string  `+"`gorm:\"column:id\"`"+`
	ErrorMessage string  `+"`gorm:\"column:error_message\"`"+`
	CancelledBy  *string `+"`gorm:\"column:cancelled_by\"`"+`
}
`)
	writeRepoFile(t, repo, "internal/dao/query/collection_tasks.gen.go", `package query

import "example.com/app/internal/model/entity"

type collectionTask struct {
	CancelledBy string
}

func (collectionTask) Take() *entity.CollectionTask { return nil }
`)

	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("runImpact test failed: %v", err)
	}
	assertEqualSlice(t, []string{"./internal/logic/collection"}, got)
}

func TestEnumSummaryAndOutputDirSkipped(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"internal/types/workflow.go": `package types

type WorkflowType string

const (
	WorkflowTypeExec WorkflowType = "exec"
)

func (w WorkflowType) Summary() string { return string(w) }

type StartRequest struct {
	WorkflowType WorkflowType
}
`,
		"internal/execpkg/exec.go": `package execpkg

import "example.com/app/internal/types"

type FinishReq struct {
	Summary string
}

func Start() any {
	_ = types.StartRequest{WorkflowType: types.WorkflowTypeExec}
	return FinishReq{Summary: "ok"}
}
`,
		"internal/execpkg/exec_test.go": `package execpkg

import "testing"

func TestStart(t *testing.T) { _ = Start() }
`,
		"output/backup/stale.go": `package backup

import "example.com/app/internal/types"

var Ref = types.WorkflowTypeExec
`,
	})

	writeRepoFile(t, repo, "internal/types/workflow.go", `package types

type WorkflowType string

const (
	WorkflowTypeExec WorkflowType = "exec"
	WorkflowTypeHeal WorkflowType = "heal"
)

func (w WorkflowType) Summary() string {
	if w == WorkflowTypeHeal {
		return "heal"
	}
	return string(w)
}

type StartRequest struct {
	WorkflowType WorkflowType
}
`)

	testPkgs, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("runImpact test failed: %v", err)
	}
	assertEqualSlice(t, nil, testPkgs)

	downstreamPkgs, err := runImpact(repo, "HEAD", modeLintDownstream, false, false)
	if err != nil {
		t.Fatalf("runImpact downstream failed: %v", err)
	}
	// execpkg 引用了 WorkflowTypeExec，需留在 lint-downstream 做 exhaustive 检查，但 output/backup 必须被忽略。
	assertEqualSlice(t, []string{"./internal/execpkg", "./internal/types"}, downstreamPkgs)
}

func TestGenericMethodsConstCarriersStructMetaAndComposition(t *testing.T) {
	// 1. 通用方法名经结构体字段、包装字段、Mock EXPECT 链与导出枚举常量调用时必须命中下游包。
	t.Run("generic_methods_and_const_carriers_are_not_dropped", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"internal/cfg/cfg.go": `package cfg

type CallbackConfig struct {
	Host string
}

func (c CallbackConfig) Validate() error { return nil }

type Config struct {
	Callback CallbackConfig
}

type Mode string

const (
	ModeFast Mode = "fast"
)

func (m Mode) CustomLabel() string { return string(m) }
`,
			"internal/app/app.go": `package app

import "example.com/app/internal/cfg"

type Container struct {
	Config cfg.Config
}

func New() *Container { return &Container{} }
`,
			"internal/cmd/callback/main.go": `package callback

import "example.com/app/internal/app"

func Start(c *app.Container) error { return c.Config.Callback.Validate() }
`,
			"internal/cmd/callback/main_test.go": `package callback

import "testing"

func TestStart(t *testing.T) { _ = Start(nil) }
`,
			"internal/constcaller/caller.go": `package constcaller

import "example.com/app/internal/cfg"

func Label() string { return cfg.ModeFast.CustomLabel() }
`,
			"internal/constcaller/caller_test.go": `package constcaller

import "testing"

func TestLabel(t *testing.T) { _ = Label() }
`,
			"mocks/svc/mock.go": `package svc

type MockSvc struct{}
type MockSvc_Expecter struct{}
type MockSvc_Update_Call struct{}

func (m *MockSvc) EXPECT() *MockSvc_Expecter { return &MockSvc_Expecter{} }
func (e *MockSvc_Expecter) Update() *MockSvc_Update_Call { return &MockSvc_Update_Call{} }
`,
			"internal/ctrl/suite_test.go": `package ctrl

import (
	"testing"

	"example.com/app/mocks/svc"
)

type ctrlSuite struct {
	service *svc.MockSvc
}

func TestUpdate(t *testing.T) {
	var s ctrlSuite
	_ = s.service.EXPECT().Update()
}
`,
		})

		writeRepoFile(t, repo, "internal/cfg/cfg.go", `package cfg

type CallbackConfig struct {
	Host string
}

func (c CallbackConfig) Validate() error { return nil }

type Config struct {
	Callback CallbackConfig
}

type Mode string

const (
	ModeFast Mode = "fast"
)

func (m Mode) CustomLabel() string { return "v2:" + string(m) }
`)
		gotConst, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact const carrier failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/constcaller"}, gotConst)

		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/cfg/cfg.go", `package cfg

import "errors"

type CallbackConfig struct {
	Host string
}

func (c CallbackConfig) Validate() error { return errors.New("bad") }

type Config struct {
	Callback CallbackConfig
}

type Mode string

const (
	ModeFast Mode = "fast"
)

func (m Mode) CustomLabel() string { return string(m) }
`)
		gotField, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact struct-field Validate failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/cmd/callback"}, gotField)

		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "mocks/svc/mock.go", `package svc

type MockSvc struct{}
type MockSvc_Expecter struct{}
type MockSvc_Update_Call struct{}

func (m *MockSvc) EXPECT() *MockSvc_Expecter { return &MockSvc_Expecter{} }
func (e *MockSvc_Expecter) Update(x int) *MockSvc_Update_Call { return &MockSvc_Update_Call{} }
`)
		gotMock, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact mock EXPECT chain failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/ctrl"}, gotMock)
	})

	// 2. 结构体泛型约束变更、字段顺序调整、类型别名切换必须被识别并污染调用方。
	t.Run("struct_type_params_order_and_alias_changes_detected", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"internal/model/model.go": `package model

type Box[T any] struct {
	V T
}

type Pair struct {
	A int
	B string
}

type Alias struct {
	X int
}
`,
			"internal/usebox/use.go": `package usebox

import "example.com/app/internal/model"

func F() model.Box[[]int] { return model.Box[[]int]{} }
`,
			"internal/usebox/use_test.go": `package usebox

import "testing"

func TestF(t *testing.T) { _ = F() }
`,
			"internal/usepair/use.go": `package usepair

import "example.com/app/internal/model"

func P() model.Pair { return model.Pair{1, "x"} }
`,
			"internal/usepair/use_test.go": `package usepair

import "testing"

func TestP(t *testing.T) { _ = P() }
`,
			"internal/usealias/use.go": `package usealias

import "example.com/app/internal/model"

func A() model.Alias { return model.Alias{X: 1} }
`,
			"internal/usealias/use_test.go": `package usealias

import "testing"

func TestA(t *testing.T) { _ = A() }
`,
		})

		// 泛型约束 any -> comparable
		writeRepoFile(t, repo, "internal/model/model.go", `package model

type Box[T comparable] struct {
	V T
}

type Pair struct {
	A int
	B string
}

type Alias struct {
	X int
}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact type param failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/usebox"}, got)

		// 字段重排 A,B -> B,A
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/model/model.go", `package model

type Box[T any] struct {
	V T
}

type Pair struct {
	B string
	A int
}

type Alias struct {
	X int
}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact field order failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/usepair"}, got)

		// 别名切换 struct <-> = struct
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/model/model.go", `package model

type Box[T any] struct {
	V T
}

type Pair struct {
	A int
	B string
}

type Alias = struct {
	X int
}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact alias toggle failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/usealias"}, got)
	})

	// 3. 跨包嵌套结构体、同包非结构体包装类型、多个跨包匿名嵌入及互递归类型图均不漏算、不污染缓存。
	t.Run("cross_pkg_nested_structs_wrappers_multi_embed_and_mutual_recursion", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"internal/meta/meta.go": `package meta

type Meta struct{}
type Base[T any] struct{ Item T }
`,
			"internal/contract/stats.go": `package contract

type Stats struct {
	Count int64 ` + "`json:\"count\"`" + `
}
`,
			"internal/vo/vo.go": `package vo

import (
	"example.com/app/internal/contract"
	"example.com/app/internal/meta"
)

type Funnel struct {
	Stats map[string]contract.Stats ` + "`json:\"stats\"`" + `
}

type FunnelList []Funnel

type Detail struct {
	meta.Meta
	meta.Base[FunnelList]
}
`,
			"internal/ctrl/ctrl.go": `package ctrl

import "example.com/app/internal/vo"

func Handle() vo.Detail { return vo.Detail{} }
`,
			"internal/ctrl/ctrl_test.go": `package ctrl

import "testing"

func TestHandle(t *testing.T) { _ = Handle() }
`,
			"internal/graph/graph.go": `package graph

type Parent struct{}
type Child struct{}

func (p *Parent) GetChild() *Child { return nil }
func (c *Child) GetParent() *Parent { return nil }
func (p *Parent) Ping() string { return "p" }
func (c *Child) Pong() string { return "c" }
func NewChild() *Child { return &Child{} }
`,
			"internal/usegraph/use.go": `package usegraph

import "example.com/app/internal/graph"

func Run() string {
	c := graph.NewChild()
	return c.GetParent().Ping()
}
`,
			"internal/usegraph/use_test.go": `package usegraph

import "testing"

func TestRun(t *testing.T) { _ = Run() }
`,
		})

		// 修改 contract.Stats -> 须穿透 vo.Funnel -> vo.FunnelList -> vo.Detail（多跨包匿名嵌入）-> internal/ctrl。
		writeRepoFile(t, repo, "internal/contract/stats.go", `package contract

type Stats struct {
	Count int64 `+"`json:\"count\"`"+`
	Extra int64 `+"`json:\"extra\"`"+`
}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact cross-pkg composition failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/ctrl"}, got)

		// 同时改 Child.Pong 与 Parent.Ping，验证互递归类型图不会缓存不完整的 Parent holders。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/graph/graph.go", `package graph

type Parent struct{}
type Child struct{}

func (p *Parent) GetChild() *Child { return nil }
func (c *Child) GetParent() *Parent { return nil }
func (p *Parent) Ping() string { return "p2" }
func (c *Child) Pong() string { return "c2" }
func NewChild() *Child { return &Child{} }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact mutual recursion failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/usegraph"}, got)
	})

	// 4. 二轮回归：大型环图多节点 SCC 快速收敛缓存、非导出->导出->外层类型传播、常量重导出/别名/多变量 spec、
	// 无 tag 新增字段不扩大全结构体污染、多 _ 字段与跨包嵌入、空白调用初始化、导出接收者非导出 helper 方法与局部变量遮蔽包别名。
	t.Run("second_pass_scc_const_struct_init_helper_and_shadowing", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			// A. 环状类型图（6 节点强连通环 + 外部同名符号 entity.Node 不污染本地 identRefs）
			"internal/entity/node.go": `package entity

type Node struct{ ID int }
`,
			"internal/cycle/cycle.go": `package cycle

import "example.com/app/internal/entity"

type N0 struct{}
type N1 struct{}
type N2 struct{}
type N3 struct{}
type N4 struct{}
type N5 struct{}

func (n *N0) Next() *N1 { return nil }
func (n *N1) Next() *N2 { return nil }
func (n *N2) Next() *N3 { return nil }
func (n *N3) Next() *N4 { return nil }
func (n *N4) Next() *N5 { return nil }
func (n *N5) Next() *N0 { return nil }
func (n *N0) Value() int { return 1 }
func (n *N3) UsesEntity(e *entity.Node) int { return e.ID }
func NewN5() *N5 { return &N5{} }
`,
			"internal/usecycle/use.go": `package usecycle

import "example.com/app/internal/cycle"

func Run() int { return cycle.NewN5().Next().Value() }
`,
			"internal/usecycle/use_test.go": `package usecycle

import "testing"

func TestRun(t *testing.T) { _ = Run() }
`,
			// B. 非导出结构体 -> 导出结构体 -> 外层导出结构体；非结构体导出类型 -> 外层结构体
			"internal/schema/schema.go": `package schema

type innerRow struct{ Val int }
type Middle struct{ Row innerRow }
type Outer struct{ Mid Middle }

type Tags []string
type Tagged struct{ Items Tags }
`,
			"internal/useouter/use.go": `package useouter

import "example.com/app/internal/schema"

func Load() schema.Outer { return schema.Outer{} }
`,
			"internal/useouter/use_test.go": `package useouter

import "testing"

func TestLoad(t *testing.T) { _ = Load() }
`,
			"internal/usetagged/use.go": `package usetagged

import "example.com/app/internal/schema"

func Load() schema.Tagged { return schema.Tagged{} }
`,
			"internal/usetagged/use_test.go": `package usetagged

import "testing"

func TestLoad(t *testing.T) { _ = Load() }
`,
			// C. 常量跨包重导出 + 同包别名 + 多变量 const spec
			"internal/mode/mode.go": `package mode

type Mode string

const (
	_, ModeFast = 1, (Mode)("fast")
	modeAlias   = ModeFast
	ExportAlias = modeAlias
)

func (m Mode) Label() string { return string(m) }
`,
			"internal/midconst/mid.go": `package midconst

import "example.com/app/internal/mode"

const DefaultMode = mode.ExportAlias
`,
			"internal/useconst/use.go": `package useconst

import "example.com/app/internal/midconst"

func Get() string { return midconst.DefaultMode.Label() }
`,
			"internal/useconst/use_test.go": `package useconst

import "testing"

func TestGet(t *testing.T) { _ = Get() }
`,
			// D. 无 tag 字段新增不扩大全结构体污染 + 多 _ 字段 + 跨包嵌入字段成员
			"internal/embedbase/base.go": `package embedbase

type Base struct{ X int }
`,
			"internal/dto/dto.go": `package dto

import "example.com/app/internal/embedbase"

type Payload struct {
	_ [4]byte
	A int
	_ [8]byte
}
type WithEmbed struct {
	embedbase.Base
}
func NewWithEmbed() *WithEmbed { return &WithEmbed{} }
`,
			"internal/usedto/use.go": `package usedto

import "example.com/app/internal/dto"

func ReadA(p dto.Payload) int { return p.A }
`,
			"internal/usedto/use_test.go": `package usedto

import "testing"

func TestReadA(t *testing.T) { _ = ReadA(dto.Payload{}) }
`,
			"internal/useembed/use.go": `package useembed

import "example.com/app/internal/dto"

func ReadBase() int { return dto.NewWithEmbed().Base.X }
`,
			"internal/useembed/use_test.go": `package useembed

import "testing"

func TestReadBase(t *testing.T) { _ = ReadBase() }
`,
			// E. 空白调用初始化 var _ = reg.Register(...) + 导出接收者的非导出 helper 方法 + 局部变量遮蔽包别名
			"internal/reg/reg.go": `package reg

func Register(name string) int { return len(name) }
`,
			"internal/plugin/plugin.go": `package plugin

import "example.com/app/internal/reg"

var _ = reg.Register("v1")
`,
			"internal/useplugin/use_test.go": `package useplugin

import (
	"testing"
	_ "example.com/app/internal/plugin"
)

func TestPlugin(t *testing.T) {}
`,
			"internal/dep/dep.go": `package dep

func Compute() int { return 1 }
`,
			"internal/svc/svc.go": `package svc

import "example.com/app/internal/dep"

type Service struct{}

func (s *Service) helper() int { return dep.Compute() }
func (s *Service) Public() int { return s.helper() }
func New() *Service { return &Service{} }
`,
			"internal/usesvc/use.go": `package usesvc

import "example.com/app/internal/svc"

func Call() int {
	// 局部变量 svc 遮蔽导入别名 svc，仍须追踪其方法调用 Public()。
	s := svc.New()
	return runShadowed(s)
}

func runShadowed(svc *svc.Service) int { return svc.Public() }
`,
			"internal/usesvc/use_test.go": `package usesvc

import "testing"

func TestCall(t *testing.T) { _ = Call() }
`,
		})

		// 1. 6 节点 SCC 环图下修改 N0.Value() -> 命中 usecycle 且 SCC 结果被缓存。
		writeRepoFile(t, repo, "internal/cycle/cycle.go", `package cycle

import "example.com/app/internal/entity"

type N0 struct{}
type N1 struct{}
type N2 struct{}
type N3 struct{}
type N4 struct{}
type N5 struct{}

func (n *N0) Next() *N1 { return nil }
func (n *N1) Next() *N2 { return nil }
func (n *N2) Next() *N3 { return nil }
func (n *N3) Next() *N4 { return nil }
func (n *N4) Next() *N5 { return nil }
func (n *N5) Next() *N0 { return nil }
func (n *N0) Value() int { return 2 }
func (n *N3) UsesEntity(e *entity.Node) int { return e.ID }
func NewN5() *N5 { return &N5{} }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact scc failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/usecycle"}, got)

		// 2. 非导出 innerRow -> 导出 Middle -> 导出 Outer；导出非 struct Tags -> Tagged。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/schema/schema.go", `package schema

type innerRow struct{ Val int64 }
type Middle struct{ Row innerRow }
type Outer struct{ Mid Middle }

type Tags []int
type Tagged struct{ Items Tags }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact nested schema failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/useouter", "./internal/usetagged"}, got)

		// 3. 常量多变量 spec + 同包别名 + 跨包重导出载体。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/mode/mode.go", `package mode

type Mode string

const (
	_, ModeFast = 1, (Mode)("fast")
	modeAlias   = ModeFast
	ExportAlias = modeAlias
)

func (m Mode) Label() string { return "v2:" + string(m) }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact const carrier failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/useconst"}, got)

		// 4a. 新增无 tag 字段 B 不得误污染只读 A 的 usedto。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/dto/dto.go", `package dto

import "example.com/app/internal/embedbase"

type Payload struct {
	_ [4]byte
	A int
	_ [8]byte
	B string
}
type WithEmbed struct {
	embedbase.Base
}
func NewWithEmbed() *WithEmbed { return &WithEmbed{} }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact untagged field add failed: %v", err)
		}
		assertEqualSlice(t, nil, got)

		// 4b. 修改第一个 _ 字段（原本被第二个 _ 覆盖）+ 跨包嵌入字段变更 -> 分别命中 usedto 与 useembed。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/dto/dto.go", `package dto

import "example.com/app/internal/embedbase"

type Payload struct {
	_ [16]byte
	A int
	_ [8]byte
}
type WithEmbed struct {
	*embedbase.Base
}
func NewWithEmbed() *WithEmbed { return &WithEmbed{} }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact blank and embed failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/usedto", "./internal/useembed"}, got)

		// 5. 修改空白调用初始化 var _ = reg.Register(...) -> 命中空白导入者 useplugin。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/plugin/plugin.go", `package plugin

import "example.com/app/internal/reg"

var _ = reg.Register("v2")
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact blank var init failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/useplugin"}, got)

		// 6. 跨包变更 -> 导出接收者 Service.helper() -> Service.Public() -> 参数遮蔽包别名 svc 的 usesvc。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/dep/dep.go", `package dep

func Compute() int { return 2 }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact helper and shadow failed: %v", err)
		}
		assertEqualSlice(t, []string{"./internal/usesvc"}, got)
	})
}

func analyzeTestRepo(t *testing.T, repo string) (*diffAnalysis, *repoIndex) {
	t.Helper()
	changed, err := collectChangedFiles(repo, "HEAD")
	if err != nil {
		t.Fatalf("collect changed files: %v", err)
	}
	idx, err := buildRepoIndex(repo)
	if err != nil {
		t.Fatalf("build index: %v", err)
	}
	analysis, err := analyzeDiff(repo, "HEAD", idx, changed)
	if err != nil {
		t.Fatalf("analyze diff: %v", err)
	}
	return analysis, idx
}

func initTestGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	gitRun(t, dir, "config", "user.name", "Test")
	for rel, content := range files {
		writeRepoFile(t, dir, rel, content)
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-q", "-m", "initial")
	return dir
}

func resetGitRepo(t *testing.T, dir string) {
	t.Helper()
	gitRun(t, dir, "checkout", "--", ".")
	gitRun(t, dir, "clean", "-fdq")
}

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	mkdirErr := os.MkdirAll(filepath.Dir(full), 0o750)
	if mkdirErr != nil {
		t.Fatalf("mkdir %s: %v", rel, mkdirErr)
	}
	writeErr := os.WriteFile(full, []byte(content), 0o600)
	if writeErr != nil {
		t.Fatalf("write %s: %v", rel, writeErr)
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func assertEqualSlice(t *testing.T, want, got []string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("slice length mismatch: want %v, got %v", want, got)
	}
	for i := range want {
		if want[i] != got[i] {
			t.Fatalf("slice mismatch at %d: want %v, got %v", i, want, got)
		}
	}
}

func TestImpactMethodValuesAndExpressions(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"provider/client.go": `package provider

type Client struct{}
func (Client) Read() int { return 1 }
`,
		"methodvalue/value.go": `package methodvalue

import "example.com/app/provider"

func Read() int {
	client := provider.Client{}
	read := client.Read
	return read()
}
`,
		"methodexpression/expr.go": `package methodexpression

import "example.com/app/provider"

var Read = provider.Client.Read
`,
		"literalkey/key.go": `package literalkey

import "example.com/app/provider"

type Request struct {
	Client provider.Client
	Read bool
}

var Input = Request{Read: true}
`,
		"same_name_unrelated/unrelated.go": `package unrelated

import _ "example.com/app/provider"

type Other struct{}
func (Other) Read() int { return 0 }
var Read = Other{}.Read
`,
	})
	writeRepoFile(t, repo, "provider/client.go", `package provider

type Client struct{}
func (Client) Read() int { return 2 }
`)
	got, err := runImpact(repo, "HEAD", modeTest, true, false)
	if err != nil {
		t.Fatalf("runImpact method references failed: %v", err)
	}
	assertEqualSlice(t, []string{"./methodexpression", "./methodvalue", "./provider"}, got)
}

func TestImpactMethodThroughPackageInitialization(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"provider/provider.go": `package provider

type Provider struct{}
func (Provider) MeasureQuota() int { return 1 }
`,
		"registry/registry.go": `package registry

type API interface{ MeasureQuota() int }
var Current API
func Register(api API) bool { Current = api; return true }
`,
		"plugin/plugin.go": `package plugin

import (
	"example.com/app/provider"
	"example.com/app/registry"
)

func init() { registry.Current = provider.Provider{} }
`,
		"consumer/consumer_test.go": `package consumer

import (
	"testing"
	_ "example.com/app/plugin"
	"example.com/app/registry"
)

func TestMeasureQuota(t *testing.T) {
	if got := registry.Current.MeasureQuota(); got != 1 { t.Fatalf("MeasureQuota() = %d; want 1", got) }
}
`,
		"helperplugin/plugin.go": `package helperplugin

import (
	"example.com/app/provider"
	"example.com/app/registry"
)

func install() { registry.Current = provider.Provider{} }
func init() { install() }
`,
		"helperconsumer/consumer_test.go": `package helperconsumer

import (
	"testing"
	_ "example.com/app/helperplugin"
	"example.com/app/registry"
)

func TestMeasureQuota(t *testing.T) {
	if got := registry.Current.MeasureQuota(); got != 1 { t.Fatalf("MeasureQuota() = %d; want 1", got) }
}
`,
		"varplugin/plugin.go": `package varplugin

import (
	"example.com/app/provider"
	"example.com/app/registry"
)

var _ = registry.Register(provider.Provider{})
`,
		"varconsumer/consumer_test.go": `package varconsumer

import (
	"testing"
	_ "example.com/app/varplugin"
	"example.com/app/registry"
)

func TestMeasureQuota(t *testing.T) {
	if got := registry.Current.MeasureQuota(); got != 1 { t.Fatalf("MeasureQuota() = %d; want 1", got) }
}
`,
		"helpervarplugin/plugin.go": `package helpervarplugin

import (
	"example.com/app/provider"
	"example.com/app/registry"
)

func install() bool { return registry.Register(provider.Provider{}) }
var _ = install()
`,
		"helpervarconsumer/consumer_test.go": `package helpervarconsumer

import (
	"testing"
	_ "example.com/app/helpervarplugin"
	"example.com/app/registry"
)

func TestMeasureQuota(t *testing.T) {
	if got := registry.Current.MeasureQuota(); got != 1 { t.Fatalf("MeasureQuota() = %d; want 1", got) }
}
`,
		"staticassertion/assertion.go": `package staticassertion

import (
	"example.com/app/provider"
	"example.com/app/registry"
)

var _ registry.API = (*provider.Provider)(nil)
var _ = func() { registry.Register(provider.Provider{}) }
`,
		"unrelated/unrelated_test.go": `package unrelated

import (
	"testing"
	_ "example.com/app/staticassertion"
)

type Other struct{}
func (Other) MeasureQuota() int { return 0 }
func TestMeasureQuota(t *testing.T) { _ = Other{}.MeasureQuota() }
`,
	})
	writeRepoFile(t, repo, "provider/provider.go", `package provider

type Provider struct{}
func (Provider) MeasureQuota() int { return 2 }
`)
	got, err := runImpact(repo, "HEAD", modeTest, true, false)
	if err != nil {
		t.Fatalf("runImpact for package initialization failed: %v", err)
	}
	assertEqualSlice(t, []string{"./consumer", "./helperconsumer", "./helpervarconsumer", "./provider", "./varconsumer"}, got)
}

func TestImpactPass3PrecisionAndSoundness(t *testing.T) {
	// 1. 测试专用导入（_test.go 导入）与外部测试包自导入（package src_test 导入 src）不得将 init/allExports 污染扩散到下游。
	t.Run("test-only import does not propagate init taint to downstream importers", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"src/src.go": `package src

func init() { _ = 1 }
func Exported() int { return 1 }
`,
			"src/src_ext_test.go": `package src_test

import (
	"testing"
	"example.com/app/src"
)

func TestSrcExt(t *testing.T) { _ = src.Exported() }
`,
			"mid/mid.go": `package mid

func Helper() int { return 42 }
`,
			"mid/mid_test.go": `package mid

import (
	"testing"
	_ "example.com/app/src"
)

func TestMid(t *testing.T) { _ = Helper() }
`,
			"downstream/down.go": `package downstream

import "example.com/app/mid"

func UseMid() int { return mid.Helper() }
`,
			"downstream/down_test.go": `package downstream

import "testing"

func TestDown(t *testing.T) { _ = UseMid() }
`,
		})
		writeRepoFile(t, repo, "src/src.go", `package src

func init() { _ = 2 }
func Exported() int { return 1 }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("runImpact failed: %v", err)
		}
		assertEqualSlice(t, []string{"./mid", "./src"}, got)
	})

	// 2. 隐式重复 const 声明（继承上一行的类型与表达式）、多返回值 var 声明、局部变量遮蔽导入别名调用非导出方法、新增非导出/空白字段、内嵌接口变更。
	t.Run("implicit const refs, multi-return var, shadowed alias helper, unexported field, and embedded interface", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"cfg/cfg.go": `package cfg

type Mode int
const Base = 1
`,
			"consts/consts.go": `package consts

import "example.com/app/cfg"

const (
	ModeA cfg.Mode = iota
	ModeB
)

const (
	OffA = cfg.Base + iota
	OffB
)
`,
			"useconst/use.go": `package useconst

import "example.com/app/consts"

func UseB() any { return consts.ModeB }
func UseOffB() int { return consts.OffB }
`,
			"useconst/use_test.go": `package useconst

import "testing"

func TestUse(t *testing.T) { _, _ = UseB(), UseOffB() }
`,
			"vars/vars.go": `package vars

func pair() (int, int) { return 1, 2 }

var A, B = pair()
`,
			"usevar/use.go": `package usevar

import "example.com/app/vars"

func GetB() int { return vars.B }
`,
			"usevar/use_test.go": `package usevar

import "testing"

func TestGetB(t *testing.T) { _ = GetB() }
`,
			"dep/dep.go": `package dep

func Ping() int { return 1 }
`,
			"shadow/shadow.go": `package shadow

import "example.com/app/dep"

type svc struct{}

func (s *svc) helper() int { return 1 }

func Run() int {
	_ = dep.Ping()
	dep := &svc{}
	return dep.helper()
}
`,
			"useshadow/use_test.go": `package useshadow

import (
	"testing"
	"example.com/app/shadow"
)

func TestShadow(t *testing.T) { _ = shadow.Run() }
`,
			"model/model.go": `package model

type Payload struct {
	ID int
}

type Inner interface {
	Do()
}

type Outer interface {
	Inner
}
`,
			"usepayload/use_test.go": `package usepayload

import (
	"testing"
	"example.com/app/model"
)

func TestPayload(t *testing.T) { _ = model.Payload{ID: 1} }
`,
			"useouter/use_test.go": `package useouter

import (
	"testing"
	"example.com/app/model"
)

func TestOuter(t *testing.T) { var o model.Outer; _ = o }
`,
		})

		// 2a. 改动 cfg.Mode，必须通过隐式继承 const ModeB 命中 ./useconst。
		writeRepoFile(t, repo, "cfg/cfg.go", `package cfg

type Mode int64
const Base = 1
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("implicit const type ref failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useconst"}, got)

		// 2b. 改动 cfg.Base，必须通过隐式继承 const OffB 命中 ./useconst。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "cfg/cfg.go", `package cfg

type Mode int
const Base = 2
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("implicit const value ref failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useconst"}, got)

		// 2c. 改动多返回值 var A, B = pair() 的 RHS，必须污染 B 并命中 ./usevar。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "vars/vars.go", `package vars

func pair() (int, int) { return 1, 2 }
func pair2() (int, int) { return 3, 4 }

var A, B = pair2()
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("multi-return var failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usevar"}, got)

		// 2d. 改动被遮蔽包别名变量调用的非导出方法 helper()，必须命中 ./useshadow。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "shadow/shadow.go", `package shadow

import "example.com/app/dep"

type svc struct{}

func (s *svc) helper() int { return 2 }

func Run() int {
	_ = dep.Ping()
	dep := &svc{}
	return dep.helper()
}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("shadowed alias helper failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useshadow"}, got)

		// 2e. 结构体新增非导出字段时必须污染整个结构体类型，命中 ./usepayload。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "model/model.go", `package model

type Payload struct {
	ID     int
	secret string
}

type Inner interface {
	Do()
}

type Outer interface {
	Inner
}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("added unexported struct field failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usepayload"}, got)

		// 2f. 内嵌接口 Inner 变更方法时必须经组合传播命中仅引用 Outer 的 ./useouter。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "model/model.go", `package model

type Payload struct {
	ID int
}

type Inner interface {
	Do()
	Extra()
}

type Outer interface {
	Inner
}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("embedded interface change failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useouter"}, got)
	})

	// 3. 互递归类型环（Z <-> A <-> B）与跨包嵌入/外部同名类型隔离。
	t.Run("mutual type cycle converges completely and cross-pkg struct field does not leak local ident", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"ext/ext.go": `package ext

type Local struct{}
type Embedded struct{ Code int }
`,
			"types/types.go": `package types

import "example.com/app/ext"

type Local struct{ V int }

type ForeignHolder struct {
	ext.Embedded
	Other ext.Local
}

type Z struct{}
type A struct{}
type B struct{}

func (A) ToZ() Z { return Z{} }
func (B) ToA() A { return A{} }
func (Z) ToB() B { return B{} }
func (B) Leaf() int { return 1 }
`,
			"edgeab/ab.go": `package edgeab

import "example.com/app/types"

func RelayAZ(a types.A) types.Z { return a.ToZ() }
`,
			"edgezb/zb.go": `package edgezb

import "example.com/app/types"

func FromZ(z types.Z) types.B { return z.ToB() }
`,
			"edgeba/ba.go": `package edgeba

import "example.com/app/types"

func FromB(b types.B) types.A { return b.ToA() }
`,
			"client/client_test.go": `package client

import (
	"testing"
	"example.com/app/edgeab"
	"example.com/app/edgeba"
	"example.com/app/edgezb"
	"example.com/app/types"
)

func TestCycle(t *testing.T) {
	b := edgezb.FromZ(types.Z{})
	a := edgeba.FromB(b)
	_ = edgeab.RelayAZ(a)
	_ = b.Leaf()
}
`,
			"useforeign/use_test.go": `package useforeign

import (
	"testing"
	"example.com/app/types"
)

func TestForeignHolder(t *testing.T) {
	var h types.ForeignHolder
	_ = h.Code
}
`,
		})
		idx, err := buildRepoIndex(repo)
		if err != nil {
			t.Fatalf("buildRepoIndex failed: %v", err)
		}
		// 验证 ForeignHolder 的精确类型依赖包含 ext.Embedded 与 ext.Local，且绝不误引用同包 types.Local。
		typesPkg := idx.packages["example.com/app/types"]
		var foreignDecl *declNode
		for _, decl := range typesPkg.decls {
			if decl.kind == symType && decl.name == "ForeignHolder" {
				foreignDecl = decl
				break
			}
		}
		if foreignDecl == nil {
			t.Fatal("ForeignHolder decl not found")
		}
		extEmbSym := symID{pkgPath: "example.com/app/ext", name: "Embedded", kind: symType}
		if _, hasEmbed := foreignDecl.uses[extEmbSym]; !hasEmbed {
			t.Fatalf("expected %v in uses, got %v", extEmbSym, foreignDecl.uses)
		}
		localSym := symID{pkgPath: "example.com/app/types", name: "Local", kind: symType}
		if _, leaked := foreignDecl.uses[localSym]; leaked {
			t.Fatalf("ext.Local leaked local types.Local into uses: %v", foreignDecl.uses)
		}

		// 验证改动 types.Local 不得通过 ForeignHolder.Other (ext.Local) 误污染仅用 ForeignHolder 的 ./useforeign。
		writeRepoFile(t, repo, "types/types.go", `package types

import "example.com/app/ext"

type Local struct{ V int64 }

type ForeignHolder struct {
	ext.Embedded
	Other ext.Local
}

type Z struct{}
type A struct{}
type B struct{}

func (A) ToZ() Z { return Z{} }
func (B) ToA() A { return A{} }
func (Z) ToB() B { return B{} }
func (B) Leaf() int { return 1 }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("foreign Sel isolation runImpact failed: %v", err)
		}
		assertEqualSlice(t, nil, got)

		// 验证三元互递归环的 holder 集合完整收敛包含 ./client。
		prop := &propagator{
			idx:             idx,
			holderPkgsCache: make(map[typeRef]map[string]struct{}),
		}
		for _, name := range []string{"Z", "A", "B"} {
			h := prop.transitiveHolderPkgs(typeRef{pkgPath: "example.com/app/types", name: name}, true)
			if _, ok := h["example.com/app/client"]; !ok {
				t.Fatalf("holders(%s) missing client: %v", name, sortedKeys(h))
			}
		}
	})
}

func TestImpactPass4PrecisionAndSoundness(t *testing.T) {
	// 1. 空白标识符 _、多返回值 var 换序、var _ Iface = makeImpl() 类型引用、多名称 var 兄弟隔离、FuncLit 非调用隔离。
	t.Run("blank ident isolation, var slot reorder, blank type ref, sibling isolation, and uninvoked funclit", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"iface/iface.go": `package iface

type IFoo interface{ Foo() }
`,
			"svc/svc.go": `package svc

import "example.com/app/iface"

type sFoo struct{}

func (*sFoo) Foo() {}
func (*sFoo) helper() int { return 1 }

var _ iface.IFoo = (*sFoo)(nil)

func init() { _ = "init" }
func Unrelated() int { _ = 1; return 2 }

var a, B = 1, 2

func pair() (int, int) { return 1, 2 }

var X, Y = pair()

func doWork() {}
var handlers = map[string]func(){"k": func() { doWork() }}
`,
			"svc/svc_test.go": `package svc

import "testing"

func TestSvc(t *testing.T) { _ = Unrelated() }
`,
			"useunrelated/use_test.go": `package useunrelated

import (
	"testing"
	"example.com/app/svc"
)

func TestUnrelated(t *testing.T) { _ = svc.Unrelated() }
`,
			"useb/use_test.go": `package useb

import (
	"testing"
	"example.com/app/svc"
)

func TestB(t *testing.T) { _ = svc.B }
`,
			"usex/use_test.go": `package usex

import (
	"testing"
	"example.com/app/svc"
)

func TestX(t *testing.T) { _ = svc.X }
`,
		})

		// 1a. 修改 sFoo.helper() 不得经由 var _ iface.IFoo = (*sFoo)(nil) 把 "_" 泄露到 Unrelated()/init() 而污染 ./useunrelated。
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/iface"

type sFoo struct{}

func (*sFoo) Foo() {}
func (*sFoo) helper() int { return 2 }

var _ iface.IFoo = (*sFoo)(nil)

func init() { _ = "init" }
func Unrelated() int { _ = 1; return 2 }

var a, B = 1, 2

func pair() (int, int) { return 1, 2 }

var X, Y = pair()

func doWork() {}
var handlers = map[string]func(){"k": func() { doWork() }}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("blank ident isolation failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc"}, got)

		// 1b. 修改 var a, B = 1, 2 中的非导出 a，不得误污染同声明兄弟 B（./useb）。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/iface"

type sFoo struct{}

func (*sFoo) Foo() {}
func (*sFoo) helper() int { return 1 }

var _ iface.IFoo = (*sFoo)(nil)

func init() { _ = "init" }
func Unrelated() int { _ = 1; return 2 }

var a, B = 99, 2

func pair() (int, int) { return 1, 2 }

var X, Y = pair()

func doWork() {}
var handlers = map[string]func(){"k": func() { doWork() }}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("sibling var isolation failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc"}, got)

		// 1c. 修改多返回值 var X, Y = pair() 换序为 var Y, X = pair()，必须命中 ./svc 和 ./usex。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/iface"

type sFoo struct{}

func (*sFoo) Foo() {}
func (*sFoo) helper() int { return 1 }

var _ iface.IFoo = (*sFoo)(nil)

func init() { _ = "init" }
func Unrelated() int { _ = 1; return 2 }

var a, B = 1, 2

func pair() (int, int) { return 1, 2 }

var Y, X = pair()

func doWork() {}
var handlers = map[string]func(){"k": func() { doWork() }}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("multi-return var reorder failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc", "./usex"}, got)

		// 1d. 修改 var handlers 中未立即调用的 FuncLit 函数体，不得误标 initChanged 而污染 ./useunrelated。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/iface"

type sFoo struct{}

func (*sFoo) Foo() {}
func (*sFoo) helper() int { return 1 }

var _ iface.IFoo = (*sFoo)(nil)

func init() { _ = "init" }
func Unrelated() int { _ = 1; return 2 }

var a, B = 1, 2

func pair() (int, int) { return 1, 2 }

var X, Y = pair()

func doWork() {}
var handlers = map[string]func(){"k": func() { doWork(); doWork() }}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("uninvoked funclit failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc"}, got)

		// 1e. 修改 iface.IFoo 必须通过 var _ iface.IFoo = makeFoo() 的类型标注命中 ./svc 及其初始化依赖方。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/iface"

type sFoo struct{}

func (*sFoo) Foo() {}
func makeFoo() *sFoo { return &sFoo{} }
var _ iface.IFoo = makeFoo()
func Unrelated() int { return 2 }

var B = 2
var X = 1
`)
		gitRun(t, repo, "add", ".")
		gitRun(t, repo, "commit", "-m", "only blank call assertion")
		writeRepoFile(t, repo, "iface/iface.go", `package iface

type IFoo interface{ Foo(); Bar() }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("blank call type ref failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc", "./useb", "./useunrelated", "./usex"}, got)
	})

	// 2. 构造函数类型组合传播、同包导出方法载体与污染传播、泛型结构体约束、具名非导出初始化 var、位移枚举常量、头部插入无 tag 字段。
	t.Run("constructor composition, intra-pkg method callers, generic constraints, named var init, shift const, leading field insert", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"embedbase/base.go": `package embedbase

type Base struct{ X int }
`,
			"dto/dto.go": `package dto

import "example.com/app/embedbase"

type WithEmbed struct{ embedbase.Base }

func NewWithEmbed() *WithEmbed { return &WithEmbed{} }

type Constraint interface{ Do() }

type Box[T Constraint] struct{ V T }

type Pair struct {
	A int
	B string
}
`,
			"useembed/use_test.go": `package useembed

import (
	"testing"
	"example.com/app/dto"
)

func TestEmbed(t *testing.T) { _ = dto.NewWithEmbed().X }
`,
			"usebox/use_test.go": `package usebox

import (
	"testing"
	"example.com/app/dto"
)

type impl struct{}

func (impl) Do() {}

func TestBox(t *testing.T) { var _ dto.Box[impl] }
`,
			"usepair/use_test.go": `package usepair

import (
	"testing"
	"example.com/app/dto"
)

func TestPair(t *testing.T) { _ = dto.Pair{1, "x"} }
`,
			"item/item.go": `package item

type Item struct{}

func (Item) Do() int { return 1 }
`,
			"carrier/carrier.go": `package carrier

import "example.com/app/item"

type Client struct{}

func (c *Client) GetItem() *item.Item { return &item.Item{} }

type API interface{ Do() int }

func Current() API { return (&Client{}).GetItem() }
`,
			"usecarrier/use_test.go": `package usecarrier

import (
	"testing"
	"example.com/app/carrier"
)

func TestCarrier(t *testing.T) { _ = carrier.Current().Do() }
`,
			"intra/intra.go": `package intra

type Service struct{}

func (s *Service) Inner() int { return 1 }
func (s *Service) Outer() int { return s.Inner() }
func Entry() int { return (&Service{}).Inner() }
`,
			"useouter/use_test.go": `package useouter

import (
	"testing"
	"example.com/app/intra"
)

func TestOuter(t *testing.T) { _ = (&intra.Service{}).Outer() }
`,
			"useentry/use_test.go": `package useentry

import (
	"testing"
	"example.com/app/intra"
)

func TestEntry(t *testing.T) { _ = intra.Entry() }
`,
			"registry/registry.go": `package registry

type Plugin interface{ Measure() int }

var Cur Plugin

func Register(p Plugin) bool { Cur = p; return true }
`,
			"provider/provider.go": `package provider

type P struct{}

func (P) Measure() int { return 1 }
`,
			"namedplugin/plugin.go": `package namedplugin

import (
	"example.com/app/provider"
	"example.com/app/registry"
)

var registered = registry.Register(provider.P{})
`,
			"usenamed/use_test.go": `package usenamed

import (
	"testing"
	_ "example.com/app/namedplugin"
	"example.com/app/registry"
)

func TestNamed(t *testing.T) { _ = registry.Cur.Measure() }
`,
			"perm/perm.go": `package perm

type Perm uint

const (
	PermRead = Perm(1) << iota
	PermWrite
)

func (p Perm) Has(o Perm) bool { return p&o != 0 }
`,
			"useperm/use_test.go": `package useperm

import (
	"testing"
	"example.com/app/perm"
)

func TestPerm(t *testing.T) { _ = perm.PermWrite.Has(perm.PermRead) }
`,
		})

		// 2a. WithEmbed 嵌入变更 -> 传播到构造函数 NewWithEmbed -> 命中 ./useembed。
		writeRepoFile(t, repo, "dto/dto.go", `package dto

import "example.com/app/embedbase"

type WithEmbed struct{ *embedbase.Base }

func NewWithEmbed() *WithEmbed { return &WithEmbed{} }

type Constraint interface{ Do() }

type Box[T Constraint] struct{ V T }

type Pair struct {
	A int
	B string
}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("constructor composition failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useembed"}, got)

		// 2b. Constraint 接口新增方法 -> 经泛型结构体 Box[T Constraint] 命中 ./usebox。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "dto/dto.go", `package dto

import "example.com/app/embedbase"

type WithEmbed struct{ embedbase.Base }

func NewWithEmbed() *WithEmbed { return &WithEmbed{} }

type Constraint interface{ Do(); Extra() }

type Box[T Constraint] struct{ V T }

type Pair struct {
	A int
	B string
}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("generic struct constraint failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usebox"}, got)

		// 2c. Pair 头部插入无 tag 导出字段 W -> 位置偏移，必须命中位置字面量调用方 ./usepair。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "dto/dto.go", `package dto

import "example.com/app/embedbase"

type WithEmbed struct{ embedbase.Base }

func NewWithEmbed() *WithEmbed { return &WithEmbed{} }

type Constraint interface{ Do() }

type Box[T Constraint] struct{ V T }

type Pair struct {
	W int
	A int
	B string
}
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("leading untagged field insert failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usepair"}, got)

		// 2d. 修改 item.Item.Do() -> 经同包方法载体 carrier.Current() 命中 ./usecarrier。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "item/item.go", `package item

type Item struct{}

func (Item) Do() int { return 2 }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("intra-pkg method carrier failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usecarrier"}, got)

		// 2e. 修改 intra.Service.Inner() -> 同包调用方 Outer() 与 Entry() 命中 ./useouter 与 ./useentry。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "intra/intra.go", `package intra

type Service struct{}

func (s *Service) Inner() int { return 2 }
func (s *Service) Outer() int { return s.Inner() }
func Entry() int { return (&Service{}).Inner() }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("intra-pkg method taint failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useentry", "./useouter"}, got)

		// 2f. 具名非导出 var registered = registry.Register(provider.P{}) -> 修改 provider.P.Measure() 命中 ./usenamed。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "provider/provider.go", `package provider

type P struct{}

func (P) Measure() int { return 2 }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("named unexported var init carrier failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usenamed"}, got)

		// 2g. 位移常量 Perm(1) << iota -> 修改 Perm.Has() 命中 ./useperm。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "perm/perm.go", `package perm

type Perm uint

const (
	PermRead = Perm(1) << iota
	PermWrite
)

func (p Perm) Has(o Perm) bool { return p&o == o }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("shift const carrier failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useperm"}, got)
	})
}

func TestImpactPass5SoundnessAndPrecision(t *testing.T) {
	// 1. import 变更（空白导入、同名路径切换、dot-import）与同包导出 func/var/const 直接及跨包传递传播。
	t.Run("imports_and_intra_exported_symbols", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod":           "module example.com/app\n\ngo 1.27\n",
			"plugin/plugin.go": "package plugin\n\nfunc init() {}\n",
			"v1/calc/calc.go":  "package calc\n\nfunc Double(x int) int { return x * 2 }\n",
			"v2/calc/calc.go":  "package calc\n\nfunc Double(x int) int { return x * 3 }\n",
			"dotpkg/dotpkg.go": "package dotpkg\n\nfunc Ping() int { return 1 }\n",
			"svc/svc.go": `package svc

import "example.com/app/v1/calc"

func Compute(x int) int { return calc.Double(x) }
func Helper() int { return 1 }
func ExportedCaller() int { return Helper() }
const Base = 1
const Derived = Base + 1
func Unrelated() int { return 0 }
`,
			"svc/svc_test.go":        "package svc\n\nimport \"testing\"\n\nfunc TestSvc(t *testing.T) {}\n",
			"usecompute/use_test.go": "package usecompute\n\nimport (\n\t\"testing\"\n\t\"example.com/app/svc\"\n)\n\nfunc TestC(t *testing.T) { _ = svc.Compute(1) }\n",
			"usecaller/use_test.go":  "package usecaller\n\nimport (\n\t\"testing\"\n\t\"example.com/app/svc\"\n)\n\nfunc TestE(t *testing.T) { _ = svc.ExportedCaller() }\n",
			"usederived/use_test.go": "package usederived\n\nimport (\n\t\"testing\"\n\t\"example.com/app/svc\"\n)\n\nfunc TestD(t *testing.T) { _ = svc.Derived }\n",
			"useunrel/use_test.go":   "package useunrel\n\nimport (\n\t\"testing\"\n\t\"example.com/app/svc\"\n)\n\nfunc TestU(t *testing.T) { _ = svc.Unrelated() }\n",
			"dep/dep.go":             "package dep\n\nfunc Base() int { return 1 }\n",
			"mid/mid.go":             "package mid\n\nimport \"example.com/app/dep\"\n\nfunc Step1() int { return dep.Base() }\nfunc Step2() int { return Step1() }\n",
			"app/app_test.go":        "package app\n\nimport (\n\t\"testing\"\n\t\"example.com/app/mid\"\n)\n\nfunc TestA(t *testing.T) { _ = mid.Step2() }\n",
		})

		// 1a. 新增空白导入 _ "example.com/app/plugin" 必须命中 ./svc 及全部导入方。
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import (
	_ "example.com/app/plugin"
	"example.com/app/v1/calc"
)

func Compute(x int) int { return calc.Double(x) }
func Helper() int { return 1 }
func ExportedCaller() int { return Helper() }
const Base = 1
const Derived = Base + 1
func Unrelated() int { return 0 }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("blank import failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc", "./usecaller", "./usecompute", "./usederived", "./useunrel"}, got)

		// 1b. 同别名路径切换 v1/calc -> v2/calc 仅命中 ./svc 与 ./usecompute（不误伤 ./useunrel）。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/v2/calc"

func Compute(x int) int { return calc.Double(x) }
func Helper() int { return 1 }
func ExportedCaller() int { return Helper() }
const Base = 1
const Derived = Base + 1
func Unrelated() int { return 0 }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("swapped import alias failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc", "./usecompute"}, got)

		// 1c. 修改同包导出 Helper() 必须通过同包 ExportedCaller() 命中 ./usecaller。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/v1/calc"

func Compute(x int) int { return calc.Double(x) }
func Helper() int { return 2 }
func ExportedCaller() int { return Helper() }
const Base = 1
const Derived = Base + 1
func Unrelated() int { return 0 }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("intra exported func failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc", "./usecaller"}, got)

		// 1d. 修改同包导出常量 Base 必须通过 Derived 命中 ./usederived。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "svc/svc.go", `package svc

import "example.com/app/v1/calc"

func Compute(x int) int { return calc.Double(x) }
func Helper() int { return 1 }
func ExportedCaller() int { return Helper() }
const Base = 2
const Derived = Base + 1
func Unrelated() int { return 0 }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("intra exported const failed: %v", err)
		}
		assertEqualSlice(t, []string{"./svc", "./usederived"}, got)

		// 1e. 跨包传递导出调用链 dep.Base -> mid.Step1 -> mid.Step2 必须命中 ./app。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "dep/dep.go", "package dep\n\nfunc Base() int { return 2 }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("cross-pkg exported chain failed: %v", err)
		}
		assertEqualSlice(t, []string{"./app"}, got)
	})

	// 2. 同包成员主类型隔离（mocks 不串污）、纯辅助调用不爆炸 + 导出注册 var 传播、隐式接口方法（Value/MarshalJSON）、多文件/派生/升级枚举。
	t.Run("scoped_mocks_pure_vars_implicit_hooks_and_enums", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod":     "module example.com/app\n\ngo 1.27\n",
			"lo/lo.go":   "package lo\n\nfunc ToPtr[T any](v T) *T { return &v }\n",
			"reg/reg.go": "package reg\n\nfunc Register(v any) bool { return v != nil }\n",
			"mocks/mocks.go": `package mocks

type callBase struct{}
func (*callBase) Run(fn func()) { fn() }

type MockA_Call struct{ Call *callBase }
func (c *MockA_Call) Run(fn func()) { c.Call.Run(fn) }

type MockB_Call struct{ Call *callBase }
func (c *MockB_Call) Run(fn func()) { c.Call.Run(fn) }
`,
			"usemocka/use_test.go": "package usemocka\n\nimport (\n\t\"testing\"\n\t\"example.com/app/mocks\"\n)\n\nfunc TestA(t *testing.T) { (&mocks.MockA_Call{}).Run(func() {}) }\n",
			"usemockb/use_test.go": "package usemockb\n\nimport (\n\t\"testing\"\n\t\"example.com/app/mocks\"\n)\n\nfunc TestB(t *testing.T) { (&mocks.MockB_Call{}).Run(func() {}) }\n",
			"profile/profile.go": `package profile

import "example.com/app/lo"

type Thresholds struct{ Ratio *float64 }
var defaultThresholds = Thresholds{Ratio: lo.ToPtr(0.10)}
var rawBytes = []byte("v1")
func Default() Thresholds { _ = rawBytes; return defaultThresholds }
`,
			"vo/vo.go":             "package vo\n\nimport \"example.com/app/profile\"\n\ntype View struct{ T profile.Thresholds }\n",
			"usevo/use_test.go":    "package usevo\n\nimport (\n\t\"testing\"\n\t\"example.com/app/vo\"\n)\n\nfunc TestV(t *testing.T) { var _ vo.View }\n",
			"useprof/use_test.go":  "package useprof\n\nimport (\n\t\"testing\"\n\t\"example.com/app/profile\"\n)\n\nfunc TestP(t *testing.T) { _ = profile.Default() }\n",
			"expplugin/plugin.go":  "package expplugin\n\nimport \"example.com/app/reg\"\n\nvar Registered = reg.Register(\"v1\")\n",
			"useblank/use_test.go": "package useblank\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/expplugin\"\n)\n\nfunc TestBlank(t *testing.T) {}\n",
			"common/fileid.go":     "package common\n\ntype FileIDs []string\nfunc (f FileIDs) Value() (any, error) { return f, nil }\n",
			"wrap/wrap.go":         "package wrap\n\nimport \"example.com/app/common\"\n\ntype Row struct{ Files common.FileIDs }\nfunc NewRow() Row { return Row{} }\n",
			"usehook/use_test.go":  "package usehook\n\nimport (\n\t\"testing\"\n\t\"example.com/app/wrap\"\n)\n\nfunc TestHook(t *testing.T) { _ = wrap.NewRow() }\n",
			"enums/status.go": `package enums

type Status string

const (
	StatusActive Status = "active"
	UntypedVal          = "u"
)

func Default() Status { return StatusActive }

type Perm uint

const (
	PermRead Perm = 1 << iota
	PermWrite
)
`,
			"useenum/use_test.go": `package useenum

import (
	"testing"
	"example.com/app/enums"
)

func TestEnum(t *testing.T) {
	switch enums.Default() {
	case enums.StatusActive:
	}
}
`,
			"useperm/use_test.go": `package useperm

import (
	"testing"
	"example.com/app/enums"
)

func TestPerm(t *testing.T) {
	var p enums.Perm
	switch p {
	case enums.PermRead, enums.PermWrite:
	}
}
`,
		})

		// 2a. 修改 MockA_Call.Run 不得经同名 .Run 串污 MockB_Call.Run（./usemockb 不命中）。
		writeRepoFile(t, repo, "mocks/mocks.go", `package mocks

type callBase struct{}
func (*callBase) Run(fn func()) { fn() }

type MockA_Call struct{ Call *callBase }
func (c *MockA_Call) Run(fn func()) { c.Call.Run(fn); fn() }

type MockB_Call struct{ Call *callBase }
func (c *MockB_Call) Run(fn func()) { c.Call.Run(fn) }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("scoped mock member failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usemocka"}, got)

		// 2b. 修改含 lo.ToPtr 与 []byte(...) 的非导出 var 不得触发 initChanged 污染仅引用 profile.Thresholds 的 ./vo 和 ./usevo。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "profile/profile.go", `package profile

import "example.com/app/lo"

type Thresholds struct{ Ratio *float64 }
var defaultThresholds = Thresholds{Ratio: lo.ToPtr(0.20)}
var rawBytes = []byte("v2")
func Default() Thresholds { _ = rawBytes; return defaultThresholds }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("pure var helper failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useprof"}, got)

		// 2c. 修改带外部注册调用的导出 var Registered = reg.Register(...) 必须命中空白导入方 ./useblank。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "expplugin/plugin.go", "package expplugin\n\nimport \"example.com/app/reg\"\n\nvar Registered = reg.Register(\"v2\")\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("exported registration var failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useblank"}, got)

		// 2d. 修改隐式接口方法 FileIDs.Value() 必须命中无显式 .Value() 调用的间接持有包 ./usehook。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "common/fileid.go", "package common\n\ntype FileIDs []string\nfunc (f FileIDs) Value() (any, error) { return len(f), nil }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("implicit interface method failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usehook"}, got)

		// 2e. 多文件新增枚举常量（enums/status_extra.go）必须命中仅引用 enums.StatusActive 的 ./useenum。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "enums/status_extra.go", "package enums\n\nconst StatusSuspended Status = \"suspended\"\n")
		got, err = runImpact(repo, "HEAD", modeLintDownstream, false, false)
		if err != nil {
			t.Fatalf("multi-file enum failed: %v", err)
		}
		assertEqualSlice(t, []string{"./enums", "./useenum"}, got)

		// 2f. 派生枚举常量 PermAll = PermRead | PermWrite 与无类型常量升级为 Status 均须命中 exhaustive 下游。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "enums/status.go", `package enums

type Status string

const (
	StatusActive Status = "active"
	UntypedVal   Status = "u"
)

func Default() Status { return StatusActive }

type Perm uint

const (
	PermRead Perm = 1 << iota
	PermWrite
	PermAll = PermRead | PermWrite
)
`)
		got, err = runImpact(repo, "HEAD", modeLintDownstream, false, false)
		if err != nil {
			t.Fatalf("derived and promoted enum failed: %v", err)
		}
		assertEqualSlice(t, []string{"./enums", "./useenum", "./useperm"}, got)
	})

	// 3. 尾部追加非可比较/位置字面量无 tag 字段、query/gen.go 自身修改、括号接收者与整包删除。
	t.Run("trailing_struct_fields_query_gen_paren_recv_and_deleted_pkg", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"model/model.go": `package model

type Key struct{ A int }
type Pair struct {
	A int
	B string
}
type Safe struct{ A int }
type Box struct{}
func (b (*Box)) Ping() int { return 1 }
`,
			"usekey/use_test.go":  "package usekey\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestK(t *testing.T) { _ = map[model.Key]int{} }\n",
			"usepair/use_test.go": "package usepair\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestP(t *testing.T) { _ = model.Pair{1, \"x\"} }\n",
			"usesafe/use_test.go": "package usesafe\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestS(t *testing.T) { var s model.Safe; _ = s.A }\n",
			"usebox/use_test.go":  "package usebox\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestB(t *testing.T) { _ = (&model.Box{}).Ping() }\n",
			"internal/dao/query/gen.go": `package query

type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { return q }
func (q *Query) Begin() *QueryTx { return &QueryTx{Query: q.clone()} }
func (q *Query) WithContext() *Query { return q.clone() }
func (tx *QueryTx) Commit() error { return nil }
`,
			"internal/dao/query/users.gen.go":  "package query\n\ntype user struct{ ID int }\n",
			"internal/dao/query/orders.gen.go": "package query\n\ntype order struct{ ID int }\n",
			"useqtx/use_test.go":               "package useqtx\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestTx(t *testing.T) { tx := query.Use().Begin(); _ = tx.Commit() }\n",
			"useqctx/use_test.go":              "package useqctx\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestCtx(t *testing.T) { _ = query.Use().WithContext() }\n",
			"useorder/use_test.go":             "package useorder\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestO(t *testing.T) { _ = query.Use().Order }\n",
			"dead/dead.go":                     "package dead\n\nfunc Gone() int { return 1 }\n",
			"usedead/use_test.go":              "package usedead\n\nimport (\n\t\"testing\"\n\t\"example.com/app/dead\"\n)\n\nfunc TestDead(t *testing.T) { _ = dead.Gone() }\n",
		})

		// 3a. 尾部追加非可比较无 tag 字段 Tags []string -> 命中 ./usekey；位置字面量 Pair 追加 C int -> 命中 ./usepair；普通可比较字段 Safe 追加 B int 不误伤 ./usesafe。
		writeRepoFile(t, repo, "model/model.go", `package model

type Key struct {
	A    int
	Tags []string
}
type Pair struct {
	A int
	B string
	C int
}
type Safe struct {
	A int
	B int
}
type Box struct{}
func (b (*Box)) Ping() int { return 2 }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("trailing fields and paren recv failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usebox", "./usekey", "./usepair"}, got)

		// 3b. 直接修改 query/gen.go 自身 clone() 必须传播到 Begin/WithContext，命中 ./useqctx 与 ./useqtx。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/dao/query/gen.go", `package query

type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { return &Query{} }
func (q *Query) Begin() *QueryTx { return &QueryTx{Query: q.clone()} }
func (q *Query) WithContext() *Query { return q.clone() }
func (tx *QueryTx) Commit() error { return nil }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("query gen.go self edit failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useqctx", "./useqtx"}, got)

		// 3c. 直接修改 query/gen.go 的 QueryTx.Commit() 必须通过 Query.Begin() 命中 ./useqtx（不误伤 ./useorder）。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/dao/query/gen.go", `package query

type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { return q }
func (q *Query) Begin() *QueryTx { return &QueryTx{Query: q.clone()} }
func (q *Query) WithContext() *Query { return q.clone() }
func (tx *QueryTx) Commit() error { _ = tx; return nil }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("query QueryTx.Commit edit failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useqtx"}, got)

		// 3d. 删除整个包 dead/dead.go 必须命中残留导入方 ./usedead（modeTest 与 modeLintDownstream）。
		resetGitRepo(t, repo)
		rmErr := os.Remove(filepath.Join(repo, "dead", "dead.go"))
		if rmErr != nil {
			t.Fatalf("remove dead.go: %v", rmErr)
		}
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("deleted pkg test mode failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usedead"}, got)
		gotLint, err := runImpact(repo, "HEAD", modeLintDownstream, false, false)
		if err != nil {
			t.Fatalf("deleted pkg lint mode failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usedead"}, gotLint)
	})
}

func TestImpactPass6SoundnessAndPrecision(t *testing.T) {
	// 1. 同包接口/泛型约束/内联约束/跨包与标准库接口调度，同时保持 dao/query 签名隔离与无关类型隔离。
	t.Run("intra_and_imported_interface_generic_dispatch_and_query_isolation", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"api/api.go": `package api

type Runner interface{ Run() int }
`,
			"worker/worker.go": `package worker

import (
	"io"
	"example.com/app/api"
)

type LocalRunner interface{ Run() int }
type OtherIface interface{ Run() string }

type Impl struct{}
func (Impl) Run() int { return 1 }
func (Impl) Read(p []byte) (int, error) { return 0, io.EOF }

type Unrelated struct{}
func (Unrelated) Run() int { return 0 }

func ExecLocal(r LocalRunner) int { return r.Run() }
func ExecGeneric[T LocalRunner](r T) int { return r.Run() }
func ExecInline[T interface{ Run() int }](r T) int { return r.Run() }
func ExecImported(r api.Runner) int { return r.Run() }
func ExecStdlib(r io.Reader) (int, error) { return r.Read(nil) }
func ExecOtherSig(r OtherIface) string { return r.Run() }
func ExecUnrelated(u Unrelated) int { return u.Run() }
`,
			"uselocal/use_test.go":    "package uselocal\n\nimport (\n\t\"testing\"\n\t\"example.com/app/worker\"\n)\n\nfunc TestL(t *testing.T) { _ = worker.ExecLocal(worker.Impl{}) }\n",
			"usegeneric/use_test.go":  "package usegeneric\n\nimport (\n\t\"testing\"\n\t\"example.com/app/worker\"\n)\n\nfunc TestG(t *testing.T) { _ = worker.ExecGeneric(worker.Impl{}) }\n",
			"useinline/use_test.go":   "package useinline\n\nimport (\n\t\"testing\"\n\t\"example.com/app/worker\"\n)\n\nfunc TestI(t *testing.T) { _ = worker.ExecInline(worker.Impl{}) }\n",
			"useimported/use_test.go": "package useimported\n\nimport (\n\t\"testing\"\n\t\"example.com/app/worker\"\n)\n\nfunc TestImp(t *testing.T) { _ = worker.ExecImported(worker.Impl{}) }\n",
			"usestdlib/use_test.go":   "package usestdlib\n\nimport (\n\t\"testing\"\n\t\"example.com/app/worker\"\n)\n\nfunc TestStd(t *testing.T) { _, _ = worker.ExecStdlib(worker.Impl{}) }\n",
			"useothersig/use_test.go": "package useothersig\n\nimport (\n\t\"testing\"\n\t\"example.com/app/worker\"\n)\n\nfunc TestO(t *testing.T) { _ = worker.ExecOtherSig(nil) }\n",
			"useunrel/use_test.go":    "package useunrel\n\nimport (\n\t\"testing\"\n\t\"example.com/app/worker\"\n)\n\nfunc TestU(t *testing.T) { _ = worker.ExecUnrelated(worker.Unrelated{}) }\n",
		})

		// 1a. 修改 Impl.Run() 必须命中同包接口/泛型/内联约束/跨包接口调用方，不误伤签名不匹配的 OtherIface 和无关实体 Unrelated。
		writeRepoFile(t, repo, "worker/worker.go", `package worker

import (
	"io"
	"example.com/app/api"
)

type LocalRunner interface{ Run() int }
type OtherIface interface{ Run() string }

type Impl struct{}
func (Impl) Run() int { return 2 }
func (Impl) Read(p []byte) (int, error) { return 0, io.EOF }

type Unrelated struct{}
func (Unrelated) Run() int { return 0 }

func ExecLocal(r LocalRunner) int { return r.Run() }
func ExecGeneric[T LocalRunner](r T) int { return r.Run() }
func ExecInline[T interface{ Run() int }](r T) int { return r.Run() }
func ExecImported(r api.Runner) int { return r.Run() }
func ExecStdlib(r io.Reader) (int, error) { return r.Read(nil) }
func ExecOtherSig(r OtherIface) string { return r.Run() }
func ExecUnrelated(u Unrelated) int { return u.Run() }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("interface/generic dispatch failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usegeneric", "./useimported", "./useinline", "./uselocal"}, got)

		// 1b. 修改 Impl.Read() 必须命中经 io.Reader 调度的 ./usestdlib，不误伤其他调用方。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "worker/worker.go", `package worker

import (
	"io"
	"example.com/app/api"
)

type LocalRunner interface{ Run() int }
type OtherIface interface{ Run() string }

type Impl struct{}
func (Impl) Run() int { return 1 }
func (Impl) Read(p []byte) (int, error) { return len(p), nil }

type Unrelated struct{}
func (Unrelated) Run() int { return 0 }

func ExecLocal(r LocalRunner) int { return r.Run() }
func ExecGeneric[T LocalRunner](r T) int { return r.Run() }
func ExecInline[T interface{ Run() int }](r T) int { return r.Run() }
func ExecImported(r api.Runner) int { return r.Run() }
func ExecStdlib(r io.Reader) (int, error) { return r.Read(nil) }
func ExecOtherSig(r OtherIface) string { return r.Run() }
func ExecUnrelated(u Unrelated) int { return u.Run() }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("stdlib interface dispatch failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usestdlib"}, got)
	})

	// 2. 省略元素类型的位置字面量、dot-import 位置字面量、删除旧包后切同名包路径导入替换与外部无别名导入替换兜底。
	t.Run("elided_and_dot_unkeyed_literals_and_import_swap_recovery", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"model/model.go": `package model

type Pair struct {
	A int
	B string
}
type Safe struct{ A int }
`,
			"useslice/use_test.go": "package useslice\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestSlice(t *testing.T) { _ = []model.Pair{{1, \"x\"}} }\n",
			"useptr/use_test.go":   "package useptr\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestPtr(t *testing.T) { _ = []*model.Pair{{1, \"x\"}} }\n",
			"usemap/use_test.go":   "package usemap\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestMap(t *testing.T) { _ = map[string]model.Pair{\"k\": {1, \"x\"}} }\n",
			"usedot/use_test.go":   "package usedot\n\nimport (\n\t\"testing\"\n\t. \"example.com/app/model\"\n)\n\nfunc TestDot(t *testing.T) { _ = Pair{1, \"x\"} }\n",
			"usesafe/use_test.go":  "package usesafe\n\nimport (\n\t\"testing\"\n\t\"example.com/app/model\"\n)\n\nfunc TestSafe(t *testing.T) { var s model.Safe; _ = s.A }\n",
			"v1_calc/calc.go":      "package calc\n\nfunc Double(x int) int { return x * 2 }\n",
			"svc/svc.go":           "package svc\n\nimport \"example.com/app/v1_calc\"\n\nfunc Compute(x int) int { return calc.Double(x) }\nfunc Unrelated() int { return 0 }\n",
			"usecomp/use_test.go":  "package usecomp\n\nimport (\n\t\"testing\"\n\t\"example.com/app/svc\"\n)\n\nfunc TestC(t *testing.T) { _ = svc.Compute(1) }\n",
			"useunrel/use_test.go": "package useunrel\n\nimport (\n\t\"testing\"\n\t\"example.com/app/svc\"\n)\n\nfunc TestU(t *testing.T) { _ = svc.Unrelated() }\n",
			"extsvc/svc.go":        "package extsvc\n\nimport \"github.com/acme/go-calc-v1\"\n\nfunc Compute(x int) int { return calc.Double(x) }\nfunc Pure() int { return 0 }\n",
			"useextc/use_test.go":  "package useextc\n\nimport (\n\t\"testing\"\n\t\"example.com/app/extsvc\"\n)\n\nfunc TestEC(t *testing.T) { _ = extsvc.Compute(1) }\n",
			"useextp/use_test.go":  "package useextp\n\nimport (\n\t\"testing\"\n\t\"example.com/app/extsvc\"\n)\n\nfunc TestEP(t *testing.T) { _ = extsvc.Pure() }\n",
		})

		// 2a. Pair 尾部新增无 tag 可比较字段 C int：命中 slice/ptr/map 省略类型位置字面量与 dot-import 位置字面量，Safe 不误伤 ./usesafe。
		writeRepoFile(t, repo, "model/model.go", `package model

type Pair struct {
	A int
	B string
	C int
}
type Safe struct {
	A int
	B int
}
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("elided and dot unkeyed literals failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usedot", "./usemap", "./useptr", "./useslice"}, got)

		// 2b. 删除目录名与包名不同的 v1_calc（package calc）并新增 v2_calc（package calc）后切换 svc 导入：精准命中 ./usecomp 不误伤 ./useunrel。
		resetGitRepo(t, repo)
		rmErr := os.Remove(filepath.Join(repo, "v1_calc", "calc.go"))
		if rmErr != nil {
			t.Fatalf("remove v1_calc/calc.go: %v", rmErr)
		}
		writeRepoFile(t, repo, "v2_calc/calc.go", "package calc\n\nfunc Double(x int) int { return x * 3 }\n")
		writeRepoFile(t, repo, "svc/svc.go", "package svc\n\nimport \"example.com/app/v2_calc\"\n\nfunc Compute(x int) int { return calc.Double(x) }\nfunc Unrelated() int { return 0 }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("deleted pkg import swap failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usecomp"}, got)

		// 2c. 外部第三方包路径 basename 启发式与真实包名不一致（go-calc-v1 -> calc）：兜底命中含 selector 的 Compute，不误伤 Pure。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "extsvc/svc.go", "package extsvc\n\nimport \"github.com/acme/calc\"\n\nfunc Compute(x int) int { return calc.Double(x) }\nfunc Pure() int { return 0 }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("external unaliased import swap failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useextc"}, got)
	})

	// 3. 局部有副作用调用初始化 var、纯类型转换不爆炸、链式隐式接口、删光生产文件保留测试文件、跨文件派生枚举升级与 query/gen.go 方法防火墙。
	t.Run("local_side_effects_chained_implicit_deleted_last_prod_cross_file_enum_and_query_firewall", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			"reg/reg.go": `package reg

func Register(v string) bool { return v != "" }
`,
			"expplugin/plugin.go": `package expplugin

import "example.com/app/reg"

func registerLocal(v string) bool { return reg.Register(v) }
var Registered = registerLocal("v1")
`,
			"useblank/use_test.go": "package useblank\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/expplugin\"\n)\n\nfunc TestBlank(t *testing.T) {}\n",
			"enums/a.go": `package enums

import "time"

type Status string
func (s Status) Value() (any, error) { return string(s), nil }

const A = "a"

var _ interface{ Value() (any, error) } = Status("")
var defaultStatus = Status("a")
var defaultDur = time.Duration(5)
func Default() Status { _ = defaultDur; return defaultStatus }
`,
			"enums/b.go": `package enums

const B = A
`,
			"useenum/use_test.go": `package useenum

import (
	"testing"
	"example.com/app/enums"
)

func TestEnum(t *testing.T) {
	var s enums.Status
	switch s {
	case enums.Status("x"):
	}
}
`,
			"useenumdef/use_test.go": "package useenumdef\n\nimport (\n\t\"testing\"\n\t\"example.com/app/enums\"\n)\n\nfunc TestDef(t *testing.T) { _ = enums.Default() }\n",
			"money/money.go": `package money

type Money int
func (m Money) MarshalJSON() ([]byte, error) { return []byte("1"), nil }
`,
			"report/report.go": `package report

import (
	"encoding/json"
	"example.com/app/money"
)

type Report struct{}
func (r Report) String() string {
	b, _ := json.Marshal(money.Money(1))
	return string(b)
}
`,
			"usereport/use_test.go": "package usereport\n\nimport (\n\t\"fmt\"\n\t\"testing\"\n\t\"example.com/app/report\"\n)\n\nfunc TestReport(t *testing.T) { _ = fmt.Sprint(report.Report{}) }\n",
			"lastprod/prod.go":      "package lastprod\n\nfunc Alive() int { return 1 }\n",
			"lastprod/prod_test.go": "package lastprod\n\nimport \"testing\"\n\nfunc TestAlive(t *testing.T) {}\n",
			"uselast/use_test.go":   "package uselast\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/lastprod\"\n)\n\nfunc TestLast(t *testing.T) {}\n",
			"internal/dao/query/gen.go": `package query

type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { return q }
func (q *Query) Begin() *QueryTx { return &QueryTx{Query: q.clone()} }
func (q *Query) WithContext() *Query { return q.clone() }
`,
			"internal/dao/query/users.gen.go": `package query

type user struct{ ID int }
func (u user) clone() user { return u }
func (u user) Find() int { return u.clone().ID }
`,
			"internal/dao/query/orders.gen.go": `package query

type order struct{ ID int }
func (o order) Find() int { return o.ID }
`,
			"useuser/use_test.go":  "package useuser\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestU(t *testing.T) { _ = query.Use().User.Find() }\n",
			"useorder/use_test.go": "package useorder\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestO(t *testing.T) { _ = query.Use().Order.Find() }\n",
			"useqtx/use_test.go":   "package useqtx\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestTx(t *testing.T) { _ = query.Use().Begin() }\n",
		})

		// 3a. 导出变量调用有副作用的同包辅助函数 var Registered = registerLocal("v2") 必须命中空白导入方 ./useblank。
		writeRepoFile(t, repo, "expplugin/plugin.go", `package expplugin

import "example.com/app/reg"

func registerLocal(v string) bool { return reg.Register(v) }
var Registered = registerLocal("v2")
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("local callee side-effect var failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useblank"}, got)

		// 3b. 纯类型转换（Status("b") / time.Duration(10)）不触发 initChanged 污染 ./useenum，仅命中引用 Default 的 ./useenumdef。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "enums/a.go", `package enums

import "time"

type Status string
func (s Status) Value() (any, error) { return string(s), nil }

const A = "a"

var _ interface{ Value() (any, error) } = Status("")
var defaultStatus = Status("b")
var defaultDur = time.Duration(10)
func Default() Status { _ = defaultDur; return defaultStatus }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("pure type conversion var failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useenumdef"}, got)

		// 3c. 修改 enums/a.go 使 const A 升级为 Status，未改动的 enums/b.go（const B = A）也须同步进入 addedEnumConsts。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "enums/a.go", `package enums

import "time"

type Status string
func (s Status) Value() (any, error) { return string(s), nil }

const A Status = "a"

var _ interface{ Value() (any, error) } = Status("")
var defaultStatus = Status("a")
var defaultDur = time.Duration(5)
func Default() Status { _ = defaultDur; return defaultStatus }
`)
		analysis, _ := analyzeTestRepo(t, repo)
		if _, ok := analysis.addedEnumConsts["A"]; !ok {
			t.Fatalf("expected A in addedEnumConsts, got %v", analysis.addedEnumConsts)
		}
		if _, ok := analysis.addedEnumConsts["B"]; !ok {
			t.Fatalf("expected untouched derived const B in addedEnumConsts, got %v", analysis.addedEnumConsts)
		}

		// 3d. 链式隐式接口方法 Money.MarshalJSON -> Report.String -> fmt.Sprint(report.Report{}) 必须命中 ./usereport。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "money/money.go", `package money

type Money int
func (m Money) MarshalJSON() ([]byte, error) { return []byte("2"), nil }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("chained implicit interface failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usereport"}, got)

		// 3e. 删除包内最后一个生产文件但保留 *_test.go 时，空白导入方 ./uselast 必须命中 test 与 lint-downstream。
		resetGitRepo(t, repo)
		rmErr := os.Remove(filepath.Join(repo, "lastprod", "prod.go"))
		if rmErr != nil {
			t.Fatalf("remove lastprod/prod.go: %v", rmErr)
		}
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("deleted last prod file failed: %v", err)
		}
		assertEqualSlice(t, []string{"./lastprod", "./uselast"}, got)

		// 3f. 修改 users.gen.go 中的 user.clone() 不得经同名 clone 击穿 query/gen.go 防火墙污染 ./useqtx 或 ./useorder。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "internal/dao/query/users.gen.go", `package query

type user struct{ ID int }
func (u user) clone() user { u.ID++; return u }
func (u user) Find() int { return u.clone().ID }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("query table clone firewall failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useuser"}, got)
	})
}

func TestImpactPass7SoundnessAndPrecision(t *testing.T) {
	t.Run("struct_field_interface_holders_cross_pkg_bridge_and_unexported_receiver_methods", testImpactPass7InterfaceHoldersAndBridging)
	t.Run("pkg_rename_import_swaps_embedded_generics_aliases_and_elided_containers", testImpactPass7ImportsGenericsAndLiterals)
	t.Run("side_effects_build_tags_base_snap_block_scope_and_query_gen_transitive", testImpactPass7SideEffectsAndQueryGen)
}

func testImpactPass7InterfaceHoldersAndBridging(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		// 1a. 下游结构体字段与泛型结构体持有接口载体。
		"impl/impl.go": `package impl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Run() int { return 1 }
`,
		"iface/iface.go": `package iface

type Runner interface{ Run() int }
`,
		"dst/dst.go": `package dst

import (
	"example.com/app/iface"
	"example.com/app/impl"
)

type LocalRunner interface{ Run() int }
type LocalSvc struct{ r LocalRunner }
func (s *LocalSvc) Execute() int { return s.r.Run() }

type ImpSvc struct{ r iface.Runner }
func (s *ImpSvc) Execute() int { return s.r.Run() }

type Box[T iface.Runner] struct{ v T }
func (b Box[T]) Execute() int { return b.v.Run() }

type Other struct{}
func (Other) Run() int { return 0 }
func OtherExec() int { return Other{}.Run() }

func KeepAlive() *impl.Impl { return impl.New() }
`,
		"uselocalsvc/use_test.go": "package uselocalsvc\n\nimport (\n\t\"testing\"\n\t\"example.com/app/dst\"\n)\n\nfunc TestL(t *testing.T) { var s dst.LocalSvc; _ = s.Execute() }\n",
		"useimpsvc/use_test.go":   "package useimpsvc\n\nimport (\n\t\"testing\"\n\t\"example.com/app/dst\"\n)\n\nfunc TestI(t *testing.T) { var s dst.ImpSvc; _ = s.Execute() }\n",
		"usebox/use_test.go":      "package usebox\n\nimport (\n\t\"testing\"\n\t\"example.com/app/dst\"\n\t\"example.com/app/iface\"\n)\n\nfunc TestB(t *testing.T) { var b dst.Box[iface.Runner]; _ = b.Execute() }\n",
		"useother/use_test.go":    "package useother\n\nimport (\n\t\"testing\"\n\t\"example.com/app/dst\"\n)\n\nfunc TestO(t *testing.T) { _ = dst.OtherExec() }\n",
		// 1b. 3 包工厂接口转换：local.Client -> storage.New() Provider -> logic 持有 storage.Provider。
		"local/client.go": `package local

type Client struct{}
func NewClient() *Client { return &Client{} }
func (*Client) ListObjects() int { return 1 }
func (*Client) Ping() int { return 1 }
`,
		"storage/storage.go": `package storage

import "example.com/app/local"

type Provider interface {
	ListObjects() int
	Ping() int
}

func New() Provider { return local.NewClient() }
`,
		"usestorage/use_test.go": `package usestorage

import (
	"testing"
	"example.com/app/storage"
)

type Svc struct{ p storage.Provider }
func TestStorage(t *testing.T) { var s Svc; _ = s.p.ListObjects() }
`,
		"usestorageping/use_test.go": `package usestorageping

import (
	"testing"
	"example.com/app/storage"
)

type Svc struct{ p storage.Provider }
func TestPing(t *testing.T) { var s Svc; _ = s.p.Ping() }
`,
		// 1c. 4 包 DI：diwire 调用 diconsumer.Execute(diimpl.New())，diwire 不导入 diiface。
		"diimpl/impl.go": `package diimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Work() int { return 1 }
`,
		"diiface/iface.go": `package diiface

type Worker interface{ Work() int }
func RunWorker(w Worker) int { return w.Work() }
`,
		"diconsumer/consumer.go": `package diconsumer

import "example.com/app/diiface"

func Execute(w diiface.Worker) int { return w.Work() }
`,
		"diwire/wire.go": `package diwire

import (
	"example.com/app/diconsumer"
	"example.com/app/diimpl"
)

func Boot() int { return diconsumer.Execute(diimpl.New()) }
`,
		"usediiface/use_test.go":    "package usediiface\n\nimport (\n\t\"testing\"\n\t\"example.com/app/diiface\"\n)\n\nfunc TestW(t *testing.T) { _ = diiface.RunWorker(nil) }\n",
		"usediconsumer/use_test.go": "package usediconsumer\n\nimport (\n\t\"testing\"\n\t\"example.com/app/diconsumer\"\n)\n\nfunc TestC(t *testing.T) { _ = diconsumer.Execute(nil) }\n",
		// 1d. 非导出接收者的导出方法经 helper 传递传播至外部接口调用方，且不误伤同接收者无关方法。
		"irunner/irunner.go": `package irunner

type Runner interface {
	Exec() int
	Other() int
}
`,
		"unexp/unexp.go": `package unexp

import "example.com/app/irunner"

func helper() int { return 1 }
type sRunner struct{}
func (*sRunner) Exec() int { return helper() }
func (*sRunner) Other() int { return 0 }
func New() irunner.Runner { return &sRunner{} }
`,
		"useexec/use_test.go":      "package useexec\n\nimport (\n\t\"testing\"\n\t\"example.com/app/irunner\"\n)\n\nfunc TestExec(t *testing.T) { var r irunner.Runner; _ = r.Exec() }\n",
		"useotherexec/use_test.go": "package useotherexec\n\nimport (\n\t\"testing\"\n\t\"example.com/app/irunner\"\n)\n\nfunc TestOther(t *testing.T) { var r irunner.Runner; _ = r.Other() }\n",
		// 1e. 隐式方法与显式方法共存于同一载体类型：String() 不得截断 Get() 的载体继续传播。
		"inner/inner.go": `package inner

type Inner struct{}
func (Inner) Ping() int { return 1 }
`,
		"mid/mid.go": `package mid

import "example.com/app/inner"

type Holder struct{ In inner.Inner }
func (h Holder) String() string { _ = h.In; return "h" }
func (h Holder) Get() inner.Inner { return h.In }
`,
		"wrap/wrap.go": `package wrap

import (
	"example.com/app/inner"
	"example.com/app/mid"
)

func Pass(h mid.Holder) inner.Inner { return h.Get() }
`,
		"usewrap/use_test.go": "package usewrap\n\nimport (\n\t\"testing\"\n\t\"example.com/app/mid\"\n\t\"example.com/app/wrap\"\n)\n\nfunc TestWrap(t *testing.T) { _ = wrap.Pass(mid.Holder{}).Ping() }\n",
	})

	// 1a. 结构体字段与泛型结构体持有本地/外部接口时均须命中，不误伤无关具体类型 OtherExec。
	writeRepoFile(t, repo, "impl/impl.go", `package impl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Run() int { return 2 }
`)
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("struct field interface holder failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usebox", "./useimpsvc", "./uselocalsvc"}, got)

	// 1b. local.Client.ListObjects 经 storage.New() -> storage.Provider 命中 ./usestorage，不误伤只调 Ping 的 ./usestorageping。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "local/client.go", `package local

type Client struct{}
func NewClient() *Client { return &Client{} }
func (*Client) ListObjects() int { return 2 }
func (*Client) Ping() int { return 1 }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("cross-pkg factory interface bridge failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usestorage"}, got)

	// 1c. 4 包 DI 经 diwire -> diconsumer.Execute -> diiface.Worker 命中 ./usediconsumer 与 ./usediiface。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "diimpl/impl.go", `package diimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Work() int { return 2 }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("4-pkg DI interface bridge failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usediconsumer", "./usediiface"}, got)

	// 1d. unexp.helper -> (*sRunner).Exec -> irunner.Runner 精准命中 ./useexec，不误伤 ./useotherexec。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "unexp/unexp.go", `package unexp

import "example.com/app/irunner"

func helper() int { return 2 }
type sRunner struct{}
func (*sRunner) Exec() int { return helper() }
func (*sRunner) Other() int { return 0 }
func New() irunner.Runner { return &sRunner{} }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("unexported receiver transitive method failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useexec"}, got)

	// 1e. 隐式方法 String() 与显式方法 Get() 共存时仍须经 wrap.Pass 命中 ./usewrap。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "inner/inner.go", `package inner

type Inner struct{}
func (Inner) Ping() int { return 2 }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("mixed implicit and explicit carrier methods failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usewrap"}, got)
}

func testImpactPass7ImportsGenericsAndLiterals(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		// 2a. 包名重命名。
		"renpkg/a.go":           "package oldname\n\nfunc Val() int { return 1 }\n",
		"userenpkg/use_test.go": "package userenpkg\n\nimport (\n\t\"testing\"\n\told \"example.com/app/renpkg\"\n)\n\nfunc TestR(t *testing.T) { _ = old.Val() }\n",
		// 2b. diffImports: 别名<->无别名外部替换、双无别名错误猜测替换、标准库替换精确性。
		"extswap/swap.go": `package extswap

import (
	"fmt"
	foo "github.com/acme/lib-a"
	"github.com/acme/client-go"
)

type Box struct{ Name string }
func (box Box) Label() string { return box.Name }

func CallFoo() int { return foo.Run() }
func CallK8s() int { return k8s.Run() }
func Format(s string) string { return fmt.Sprintf("%s", s) }
func Untouched(box Box) string { return box.Label() }
`,
		"usefoo/use_test.go":       "package usefoo\n\nimport (\n\t\"testing\"\n\t\"example.com/app/extswap\"\n)\n\nfunc TestF(t *testing.T) { _ = extswap.CallFoo() }\n",
		"usek8s/use_test.go":       "package usek8s\n\nimport (\n\t\"testing\"\n\t\"example.com/app/extswap\"\n)\n\nfunc TestK(t *testing.T) { _ = extswap.CallK8s() }\n",
		"usefmt/use_test.go":       "package usefmt\n\nimport (\n\t\"testing\"\n\t\"example.com/app/extswap\"\n)\n\nfunc TestFmt(t *testing.T) { _ = extswap.Format(\"a\") }\n",
		"useuntouched/use_test.go": "package useuntouched\n\nimport (\n\t\"testing\"\n\t\"example.com/app/extswap\"\n)\n\nfunc TestU(t *testing.T) { _ = extswap.Untouched(extswap.Box{}) }\n",
		// 2c. 纯嵌入接口、跨包嵌入接口、结构体嵌入提升方法、泛型接口/方法、byte/uint8、sync.Locker。
		"extbase/base.go": `package extbase

type Base interface{ Do() int }
`,
		"geniface/gen.go": `package geniface

import (
	"sync"
	"example.com/app/extbase"
)

type Parent struct{}
func (Parent) Do() int { return 1 }

type Child struct{ Parent }
type LocalSub interface{ extbase.Base }

type Box[T any] struct{ v T }
func (b Box[T]) Get() T { return b.v }
type Getter[E any] interface{ Get() E }
type IntGetter interface{ Get() int }

type ByteCodec struct{}
func (ByteCodec) Write(p []byte) int { return len(p) }
type Uint8Writer interface{ Write(p []uint8) int }

type MyLock struct{}
func (MyLock) Lock() {}
func (MyLock) Unlock() {}

func ExecSub(s LocalSub) int { return s.Do() }
func ExecInlineEmbed(s interface{ extbase.Base }) int { return s.Do() }
func ExecGenGetter[E any](g Getter[E]) E { return g.Get() }
func ExecIntGetter(g IntGetter) int { return g.Get() }
func ExecUint8(w Uint8Writer) int { return w.Write(nil) }
func ExecLocker(l sync.Locker) { l.Lock() }
`,
		"usesub/use_test.go":    "package usesub\n\nimport (\n\t\"testing\"\n\t\"example.com/app/geniface\"\n)\n\nfunc TestSub(t *testing.T) { _ = geniface.ExecSub(geniface.Child{}) }\n",
		"useinlemb/use_test.go": "package useinlemb\n\nimport (\n\t\"testing\"\n\t\"example.com/app/geniface\"\n)\n\nfunc TestIE(t *testing.T) { _ = geniface.ExecInlineEmbed(geniface.Child{}) }\n",
		"usegenget/use_test.go": "package usegenget\n\nimport (\n\t\"testing\"\n\t\"example.com/app/geniface\"\n)\n\nfunc TestGG(t *testing.T) { _ = geniface.ExecGenGetter[int](geniface.Box[int]{}) }\n",
		"useintget/use_test.go": "package useintget\n\nimport (\n\t\"testing\"\n\t\"example.com/app/geniface\"\n)\n\nfunc TestIG(t *testing.T) { _ = geniface.ExecIntGetter(geniface.Box[int]{}) }\n",
		"useuint8/use_test.go":  "package useuint8\n\nimport (\n\t\"testing\"\n\t\"example.com/app/geniface\"\n)\n\nfunc TestU8(t *testing.T) { _ = geniface.ExecUint8(geniface.ByteCodec{}) }\n",
		"uselocker/use_test.go": "package uselocker\n\nimport (\n\t\"testing\"\n\t\"example.com/app/geniface\"\n)\n\nfunc TestLk(t *testing.T) { geniface.ExecLocker(geniface.MyLock{}) }\n",
		// 2d. 具名切片容器省略位置字面量 & 跨包结构体类型别名位置字面量。
		"litmodel/model.go": `package litmodel

type Pair struct {
	A int
	B string
}
`,
		"litalias/alias.go": `package litalias

import "example.com/app/litmodel"

type Pairs []litmodel.Pair
type PairAlias = litmodel.Pair
`,
		"usenamedslice/use_test.go": "package usenamedslice\n\nimport (\n\t\"testing\"\n\t\"example.com/app/litalias\"\n)\n\nfunc TestNS(t *testing.T) { _ = litalias.Pairs{{1, \"x\"}} }\n",
		"usealiaslit/use_test.go":   "package usealiaslit\n\nimport (\n\t\"testing\"\n\t\"example.com/app/litalias\"\n)\n\nfunc TestAL(t *testing.T) { _ = litalias.PairAlias{1, \"x\"} }\n",
		// 2e. 跨文件移动类型定义并同时修改其方法。
		"movepkg/a.go":         "package movepkg\n\ntype Moved struct{}\n",
		"movepkg/b.go":         "package movepkg\n\nfunc (Moved) Action() int { return 1 }\n",
		"usemoved/use_test.go": "package usemoved\n\nimport (\n\t\"testing\"\n\t\"example.com/app/movepkg\"\n)\n\nfunc TestMoved(t *testing.T) { _ = movepkg.Moved{}.Action() }\n",
	})

	// 2a. 修改 package 子句必须触发 allExportsChanged 命中 ./userenpkg。
	writeRepoFile(t, repo, "renpkg/a.go", "package newname\n\nfunc Val() int { return 1 }\n")
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("package rename failed: %v", err)
	}
	assertEqualSlice(t, []string{"./userenpkg"}, got)

	// 2b-1. 别名外部导入切换为无别名外部导入：命中 CallFoo（./usefoo），不误伤 ./useuntouched。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "extswap/swap.go", `package extswap

import (
	"fmt"
	"github.com/acme/lib-b"
	"github.com/acme/client-go"
)

type Box struct{ Name string }
func (box Box) Label() string { return box.Name }

func CallFoo() int { return foo.Run() }
func CallK8s() int { return k8s.Run() }
func Format(s string) string { return fmt.Sprintf("%s", s) }
func Untouched(box Box) string { return box.Label() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("aliased to unaliased external swap failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usefoo", "./usek8s"}, got)

	// 2b-1b. 无别名外部导入（猜测别名与真实包名不同）切换为显式别名导入：命中 CallK8s（./usek8s），不误伤 ./useuntouched。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "extswap/swap.go", `package extswap

import (
	"fmt"
	foo "github.com/acme/lib-a"
	k8s "github.com/acme/sdk-go"
)

type Box struct{ Name string }
func (box Box) Label() string { return box.Name }

func CallFoo() int { return foo.Run() }
func CallK8s() int { return k8s.Run() }
func Format(s string) string { return fmt.Sprintf("%s", s) }
func Untouched(box Box) string { return box.Label() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("unaliased to aliased external swap failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usek8s"}, got)

	// 2b-2. 双无别名外部导入共享错误猜测别名（client-go -> sdk-go）：命中 CallK8s（./usek8s），不误伤 ./useuntouched。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "extswap/swap.go", `package extswap

import (
	"fmt"
	foo "github.com/acme/lib-a"
	"github.com/acme/sdk-go"
)

type Box struct{ Name string }
func (box Box) Label() string { return box.Name }

func CallFoo() int { return foo.Run() }
func CallK8s() int { return k8s.Run() }
func Format(s string) string { return fmt.Sprintf("%s", s) }
func Untouched(box Box) string { return box.Label() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("shared wrong guessed alias external swap failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usek8s"}, got)

	// 2b-3. 标准库导入替换（fmt -> strings）：仅命中修改的 Format（./usefmt），不得误伤 ./useuntouched。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "extswap/swap.go", `package extswap

import (
	"strings"
	foo "github.com/acme/lib-a"
	"github.com/acme/client-go"
)

type Box struct{ Name string }
func (box Box) Label() string { return box.Name }

func CallFoo() int { return foo.Run() }
func CallK8s() int { return k8s.Run() }
func Format(s string) string { return strings.TrimSpace(s) }
func Untouched(box Box) string { return box.Label() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("stdlib import swap precision failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usefmt"}, got)

	// 2c. 嵌入式结构体提升方法 + 跨包纯嵌入接口 + 内联嵌入接口 + 泛型方法 + byte/uint8 + sync.Locker。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "geniface/gen.go", `package geniface

import (
	"sync"
	"example.com/app/extbase"
)

type Parent struct{}
func (Parent) Do() int { return 2 }

type Child struct{ Parent }
type LocalSub interface{ extbase.Base }

type Box[T any] struct{ v T }
func (b Box[T]) Get() T { var zero T; _ = zero; return b.v }
type Getter[E any] interface{ Get() E }
type IntGetter interface{ Get() int }

type ByteCodec struct{}
func (ByteCodec) Write(p []byte) int { return len(p) + 1 }
type Uint8Writer interface{ Write(p []uint8) int }

type MyLock struct{}
func (MyLock) Lock() { _ = 1 }
func (MyLock) Unlock() {}

func ExecSub(s LocalSub) int { return s.Do() }
func ExecInlineEmbed(s interface{ extbase.Base }) int { return s.Do() }
func ExecGenGetter[E any](g Getter[E]) E { return g.Get() }
func ExecIntGetter(g IntGetter) int { return g.Get() }
func ExecUint8(w Uint8Writer) int { return w.Write(nil) }
func ExecLocker(l sync.Locker) { l.Lock() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("embedded/generic/byte/locker dispatch failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usegenget", "./useinlemb", "./useintget", "./uselocker", "./usesub", "./useuint8"}, got)

	// 2d. 具名切片容器省略类型位置字面量 & 跨包类型别名位置字面量。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "litmodel/model.go", `package litmodel

type Pair struct {
	A int
	B string
	C int
}
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("named container and alias unkeyed literals failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usealiaslit", "./usenamedslice"}, got)

	// 2e. 跨文件移动类型定义并修改其方法：仍须识别 ownerExistedBefore 并命中 ./usemoved。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "movepkg/a.go", "package movepkg\n")
	writeRepoFile(t, repo, "movepkg/b.go", "package movepkg\n\ntype Moved struct{}\nfunc (Moved) Action() int { return 2 }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("cross-file type move + method edit failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usemoved"}, got)
}

func testImpactPass7SideEffectsAndQueryGen(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		// 3a. build-tag 同名函数（一个有副作用、一个纯函数）合并取并集。
		"btag/a_cgo.go": `//go:build cgo

package btag

var state = 0
func initHelper() int { state = 1; return state }
`,
		"btag/b_nocgo.go": `//go:build !cgo

package btag

func initHelper() int { return 0 }
`,
		"btag/var.go": `package btag

var Ready = initHelper()
`,
		"usebtag/use_test.go": "package usebtag\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/btag\"\n)\n\nfunc TestBtag(t *testing.T) {}\n",
		// 3b. 基线快照中未改动文件调用的旧非纯函数 Tag 变为新类型 Tag。
		"tagpkg/a.go": `package tagpkg

var counter = 0
func Tag(x int) int { counter += x; return counter }
`,
		"tagpkg/b.go": `package tagpkg

func wrap() int { return int(Tag(1)) }
`,
		"tagpkg/c.go": `package tagpkg

var V = wrap()
`,
		"usetagblank/use_test.go": "package usetagblank\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/tagpkg\"\n)\n\nfunc TestTag(t *testing.T) {}\n",
		// 3c. 局部别名写包 map、块级遮蔽、for global = range、<-pkgChan 四类副作用。
		"sepkg/se.go": `package sepkg

var (
	pkgMap  = map[string]int{}
	global  = 0
	pkgChan = make(chan int, 1)
)

func mutAlias() int { m := pkgMap; m["k"] = 1; return 1 }
func mutBlockShadow() int {
	global = 1
	if true {
		global := 2
		_ = global
	}
	return 1
}
func mutRange() int {
	for global = range []int{1, 2} {
	}
	return 1
}
func mutChanRecv() int { return <-pkgChan }

var A = mutAlias()
var B = mutBlockShadow()
var C = mutRange()
var D = mutChanRecv()
`,
		"useseblank/use_test.go": "package useseblank\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/sepkg\"\n)\n\nfunc TestSE(t *testing.T) {}\n",
		// 3d. query/gen.go 传递命中非导出方法 (*Query).clone 留在 gen.go 内，不串污 users.gen.go。
		"internal/dao/query/gen.go": `package query

var genHelper = 1
type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { _ = genHelper; return q }
func (q *Query) Begin() *QueryTx { return &QueryTx{Query: q.clone()} }
`,
		"internal/dao/query/users.gen.go": `package query

type user struct{ ID int }
func (u user) clone() user { return u }
func (u user) Find() int { return u.clone().ID }
`,
		"internal/dao/query/orders.gen.go": `package query

type order struct{ ID int }
func (o order) Find() int { return o.ID }
`,
		"useuser/use_test.go":  "package useuser\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestU(t *testing.T) { _ = query.Use().User.Find() }\n",
		"useorder/use_test.go": "package useorder\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestO(t *testing.T) { _ = query.Use().Order.Find() }\n",
		"useqtx/use_test.go":   "package useqtx\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestTx(t *testing.T) { _ = query.Use().Begin() }\n",
	})

	// 3a. build-tag 合并副作用：修改 var Ready = initHelper() 必须命中空白导入方 ./usebtag。
	writeRepoFile(t, repo, "btag/var.go", "package btag\n\nvar Ready = 0\n")
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("build-tag side-effect merge failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usebtag"}, got)

	// 3b. 基线快照重分析未改动文件：Tag 从非纯函数改为类型后，旧 var V = wrap() 仍识别为有副作用，命中 ./usetagblank。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "tagpkg/a.go", "package tagpkg\n\ntype Tag int\n")
	writeRepoFile(t, repo, "tagpkg/c.go", "package tagpkg\n\nvar V = 0\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("base snapshot unchanged file reanalysis failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usetagblank"}, got)

	// 3c. 四类包变量副作用（局部别名写 map、块级遮蔽、range 赋值、通道接收）均须命中空白导入方 ./useseblank。
	for _, tc := range []struct {
		name string
		body string
	}{
		{"alias_map", "var A = 0\nvar B = mutBlockShadow()\nvar C = mutRange()\nvar D = mutChanRecv()\n"},
		{"block_shadow", "var A = mutAlias()\nvar B = 0\nvar C = mutRange()\nvar D = mutChanRecv()\n"},
		{"range_assign", "var A = mutAlias()\nvar B = mutBlockShadow()\nvar C = 0\nvar D = mutChanRecv()\n"},
		{"chan_recv", "var A = mutAlias()\nvar B = mutBlockShadow()\nvar C = mutRange()\nvar D = 0\n"},
	} {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "sepkg/se.go", `package sepkg

var (
	pkgMap  = map[string]int{}
	global  = 0
	pkgChan = make(chan int, 1)
)

func mutAlias() int { m := pkgMap; m["k"] = 1; return 1 }
func mutBlockShadow() int {
	global = 1
	if true {
		global := 2
		_ = global
	}
	return 1
}
func mutRange() int {
	for global = range []int{1, 2} {
	}
	return 1
}
func mutChanRecv() int { return <-pkgChan }

`+tc.body)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("side effect %s failed: %v", tc.name, err)
		}
		assertEqualSlice(t, []string{"./useseblank"}, got)
	}

	// 3d. 修改 gen.go 中被 (*Query).clone 引用的 genHelper，必须命中 ./useqtx 且不串污 ./useuser 或 ./useorder。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "internal/dao/query/gen.go", `package query

var genHelper = 2
type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { _ = genHelper; return q }
func (q *Query) Begin() *QueryTx { return &QueryTx{Query: q.clone()} }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("transitive query/gen.go unexported method routing failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useqtx"}, got)
}

func TestImpactPass8SoundnessAndPrecision(t *testing.T) {
	t.Run("P0_1_to_4_and_P1_5_bridging_and_method_headers", testPass8BridgingAndMethodHeaders)
	t.Run("P1_6_7_8_12_13_build_tags_embeds_firewall_and_composition", testPass8TypesEmbedsAndQueryFirewall)
	t.Run("P1_9_10_11_side_effects_import_shadow_and_unkeyed_lits", testPass8SideEffectsImportsAndLiterals)
	t.Run("P2_1_to_8_precision_and_soundness_edge_cases", testPass8P2PrecisionAndEdgeCases)
}

func testPass8BridgingAndMethodHeaders(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		// P0 #1 + P0 #2 + P0 #3 + P1 #5(b)
		"iface/iface.go": `package iface

type Runner interface{ Run() int }
var Default Runner
func Register(r Runner) { Default = r }
func Invoke() int { return Default.Run() }
`,
		"impl/impl.go": `package impl

import "example.com/app/iface"

type Impl struct{}
func New() *Impl { return &Impl{} }
func (a Impl) Run() int { return 1 }
func RegisterAny(r iface.Runner) { iface.Register(r) }
`,
		// P0 #1: 中间本地辅助函数 buildImpl() 在 dstScope.decls 中而非初始 matched 中。
		"wirehelper/wire.go": `package wirehelper

import (
	"example.com/app/iface"
	"example.com/app/impl"
)

func buildImpl() *impl.Impl { return impl.New() }
func NewRunner() iface.Runner { return buildImpl() }
`,
		"wirehelper/wire_test.go": `package wirehelper

import "testing"

func TestWireHelper(t *testing.T) { _ = NewRunner() }
`,
		// P0 #3: 导出变量 var Default iface.Runner 赋值。
		"reg/reg.go": `package reg

import "example.com/app/iface"

var Default iface.Runner
`,
		"wirevar/wire.go": `package wirevar

import (
	"example.com/app/impl"
	"example.com/app/reg"
)

func Boot() { reg.Default = impl.New() }
`,
		"useiface/use_test.go": `package useiface

import (
	"testing"
	"example.com/app/iface"
)

func TestRun(t *testing.T) { var r iface.Runner; _ = r.Run() }
`,
		"usereg/use_test.go": `package usereg

import (
	"testing"
	"example.com/app/reg"
)

func TestReg(t *testing.T) { _ = reg.Default.Run() }
`,
		// P1 #5(b): wire 调用 impl.RegisterAny(impl.New())。
		"wiresrc/wire.go": `package wiresrc

import "example.com/app/impl"

func Boot() { impl.RegisterAny(impl.New()) }
`,
		"useinvoke/use_test.go": `package useinvoke

import (
	"testing"
	"example.com/app/iface"
)

func TestInvoke(t *testing.T) { _ = iface.Invoke() }
`,
		// P0 #4 + P1 #5(a): 返回结构体链式调用 + 内联接口/标准库接口参数。
		"diiface/iface.go": "package diiface\n\ntype Worker interface{ Work() int }\n",
		"diimpl/impl.go": `package diimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Work() int { return 1 }
func (*Impl) Read(p []byte) (int, error) { return 0, nil }
`,
		"diconsumer/consumer.go": `package diconsumer

import (
	"io"
	"example.com/app/diiface"
)

type Service struct{}
func NewService() *Service { return &Service{} }
func (*Service) Execute(w diiface.Worker) int { return w.Work() }
func ExecuteInline(w interface{ Work() int }) int { return w.Work() }
func ReadAll(r io.Reader) int { var b [1]byte; n, _ := r.Read(b[:]); return n }
`,
		"diwire/wire.go": `package diwire

import (
	"example.com/app/diconsumer"
	"example.com/app/diimpl"
)

func BootChain() int { return diconsumer.NewService().Execute(diimpl.New()) }
func BootInline() int { return diconsumer.ExecuteInline(diimpl.New()) }
func BootStdlib() int { return diconsumer.ReadAll(diimpl.New()) }
`,
		"diwire/wire_test.go": `package diwire

import "testing"

func TestBoot(t *testing.T) {
	_ = BootChain()
	_ = BootInline()
	_ = BootStdlib()
}
`,
		"usediiface/use_test.go": `package usediiface

import (
	"testing"
	"example.com/app/diiface"
)

func TestDI(t *testing.T) { var w diiface.Worker; _ = w.Work() }
`,
		// P0 #2 专用独立包，避免与上面桥接混在一起验证精准度。
		"sigiface/iface.go": "package sigiface\n\ntype Runner interface{ Run() int }\n",
		"sigimpl/impl.go": `package sigimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (a Impl) Run() int { return 1 }
`,
		"sigwire/wire.go": `package sigwire

import (
	"example.com/app/sigiface"
	"example.com/app/sigimpl"
)

func Get() sigiface.Runner { return sigimpl.New() }
func GetVal() sigiface.Runner { return sigimpl.Impl{} }
`,
		"sigwire/wire_test.go": `package sigwire

import "testing"

func TestGet(t *testing.T) { _ = Get(); _ = GetVal() }
`,
		"sigapp/app_test.go": `package sigapp

import (
	"testing"
	"example.com/app/sigiface"
)

func TestApp(t *testing.T) { var r sigiface.Runner; _ = r.Run() }
`,
	})

	// P0 #1 + P0 #3 + P1 #5(b): 修改 impl.Impl.Run 函数体（接收者与签名不变）必须桥接 ./useiface、./useinvoke、./usereg。
	writeRepoFile(t, repo, "impl/impl.go", `package impl

import "example.com/app/iface"

type Impl struct{}
func New() *Impl { return &Impl{} }
func (b Impl) Run() int { return 2 }
func RegisterAny(r iface.Runner) { iface.Register(r) }
`)
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P0 #1/#3 + P1 #5(b) failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useiface", "./useinvoke", "./usereg"}, got)

	// P0 #2(a): 纯方法体修改（含接收者变量改名）保持成员级精准度，不误击仅做类型转换的 ./sigwire。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "sigimpl/impl.go", `package sigimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (b Impl) Run() int { return 2 }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P0 #2 body-only edit failed: %v", err)
	}
	assertEqualSlice(t, []string{"./sigapp"}, got)

	// P0 #2(b): 签名变更、值→指针接收者变更、方法删除均必须污染 ownerType 并命中 ./sigwire。
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"sig_change", "package sigimpl\n\ntype Impl struct{}\nfunc New() *Impl { return &Impl{} }\nfunc (a Impl) Run() string { return \"x\" }\n"},
		{"recv_ptr_change", "package sigimpl\n\ntype Impl struct{}\nfunc New() *Impl { return &Impl{} }\nfunc (a *Impl) Run() int { return 1 }\n"},
		{"method_delete", "package sigimpl\n\ntype Impl struct{}\nfunc New() *Impl { return &Impl{} }\n"},
	} {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "sigimpl/impl.go", tc.src)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P0 #2 %s failed: %v", tc.name, err)
		}
		if !slices.Contains(got, "./sigwire") {
			t.Fatalf("P0 #2 %s expected ./sigwire in %v", tc.name, got)
		}
	}

	// P0 #4 + P1 #5(a): 链式方法调用 + 内联接口参数 + io.Reader 参数桥接。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "diimpl/impl.go", `package diimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Work() int { return 2 }
func (*Impl) Read(p []byte) (int, error) { return 0, nil }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P0 #4 + P1 #5(a) Work failed: %v", err)
	}
	assertEqualSlice(t, []string{"./diwire", "./usediiface"}, got)

	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "diimpl/impl.go", `package diimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Work() int { return 1 }
func (*Impl) Read(p []byte) (int, error) { return 1, nil }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #5(a) stdlib io.Reader failed: %v", err)
	}
	assertEqualSlice(t, []string{"./diwire"}, got)
}

func testPass8TypesEmbedsAndQueryFirewall(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		// P1 #6: build-tag 同名多版本接口。
		"btiface/a_linux.go":  "//go:build linux\n\npackage btiface\n\ntype Runner interface { Run() int; LinuxOnly() int }\n",
		"btiface/b_darwin.go": "//go:build darwin\n\npackage btiface\n\ntype Runner interface { Run() int }\n",
		"btimpl/impl.go": `package btimpl

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Run() int { return 1 }
`,
		"btdst/dst.go": `package btdst

import (
	"example.com/app/btiface"
	"example.com/app/btimpl"
)

func Exec(r btiface.Runner) int { return r.Run() }
func KeepAlive() *btimpl.Impl { return btimpl.New() }
`,
		"usebtdst/use_test.go": `package usebtdst

import (
	"testing"
	"example.com/app/btdst"
)

func TestBT(t *testing.T) { _ = btdst.Exec(nil) }
`,
		// P1 #7: 嵌入结构体新增方法满足更大接口（跨包 + 同包）。
		"embbase/base.go": `package embbase

type Base struct{}
func (Base) Do() int { return 1 }
`,
		"embchild/child.go": `package embchild

import "example.com/app/embbase"

type Child struct{ embbase.Base }
func (Child) Extra() int { return 1 }
`,
		"embiface/iface.go": "package embiface\n\ntype Service interface { Do() int; Extra() int }\n",
		"embwire/wire.go": `package embwire

import (
	"example.com/app/embchild"
	"example.com/app/embiface"
)

func NewService() embiface.Service { return embchild.Child{} }
`,
		"useemb/use_test.go": `package useemb

import (
	"testing"
	"example.com/app/embiface"
)

func TestEmb(t *testing.T) { var s embiface.Service; _ = s.Do() }
`,
		"embsame/same.go": `package embsame

type Base struct{}
func (Base) Do() int { return 1 }
type Child struct{ Base }
func (Child) Extra() int { return 1 }
type Service interface { Do() int; Extra() int }
func Exec(s Service) int { return s.Do() }
`,
		"useembsame/use_test.go": `package useembsame

import (
	"testing"
	"example.com/app/embsame"
)

func TestEmbSame(t *testing.T) { _ = embsame.Exec(nil) }
`,
		// P1 #8: query/gen.go 双向防火墙。
		"qhelper/helper.go": "package qhelper\n\nfunc Opt() int { return 1 }\n",
		"internal/dao/query/gen.go": `package query

import "example.com/app/qhelper"

type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { _ = qhelper.Opt(); return q }
func (q *Query) Begin() *QueryTx { return &QueryTx{Query: q.clone()} }
func (q *Query) StartTx() *QueryTx { return q.Begin() }
`,
		"internal/dao/query/users.gen.go": `package query

type user struct{ ID int }
func (u user) clone() user { return u }
func (u user) Find() int { return u.clone().ID }
`,
		"internal/dao/query/orders.gen.go": `package query

type order struct{ ID int }
func (o order) Find() int { return o.ID }
`,
		"useqtx/use_test.go":  "package useqtx\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestTx(t *testing.T) { _ = query.Use().StartTx() }\n",
		"usequsr/use_test.go": "package usequsr\n\nimport (\n\t\"testing\"\n\t\"example.com/app/internal/dao/query\"\n)\n\nfunc TestU(t *testing.T) { _ = query.Use().User.Find() }\n",
		// P1 #12: 定义接口类型 + 跨包嵌入结构体字段匹配。
		"defiface/iface.go": "package defiface\n\ntype Runner interface{ Run() int }\n",
		"defbase/base.go": `package defbase

import "example.com/app/defiface"

type Base struct{ R defiface.Runner }
`,
		"defimpl/impl.go": `package defimpl

import "example.com/app/defbase"

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Run() int { return 1 }

type Child struct{ defbase.Base }
func (c *Child) Execute() int { return c.R.Run() }
`,
		"defwire/wire.go": `package defwire

import (
	"example.com/app/defiface"
	"example.com/app/defimpl"
)

type MyRunner defiface.Runner
func NewRunner() MyRunner { return defimpl.New() }
`,
		"usedefiface/use_test.go": `package usedefiface

import (
	"testing"
	"example.com/app/defwire"
)

func TestDefIface(t *testing.T) { var r defwire.MyRunner; _ = r.Run() }
`,
		"usedefchild/use_test.go": `package usedefchild

import (
	"testing"
	"example.com/app/defimpl"
)

func TestDefChild(t *testing.T) { var c defimpl.Child; _ = c.Execute() }
`,
		// P1 #13: 结构体组合传播到使用接收者的导出方法 + 无接收者变量方法 TableName 不误扩散。
		"compent/entity.go": `package compent

type User struct {
	ID int
}
func (*User) TableName() string { return "users" }
`,
		"compiface/iface.go": "package compiface\n\ntype Serializer interface{ Dump() string }\n",
		"comprepo/repo.go": `package comprepo

import (
	"encoding/json"
	"example.com/app/compent"
	"example.com/app/compiface"
)

type UserRepo struct{ cached compent.User }
func (r *UserRepo) Dump() string { b, _ := json.Marshal(r.cached); return string(b) }
func New() compiface.Serializer { return &UserRepo{} }
`,
		"compsvc/svc_test.go": `package compsvc

import (
	"testing"
	"example.com/app/compiface"
)

func TestDump(t *testing.T) { var s compiface.Serializer; _ = s.Dump() }
`,
		"compunrel/unrel_test.go": `package compunrel

import (
	"testing"
	"example.com/app/compent"
)

func TestKeep(t *testing.T) { var _ *compent.User }
`,
	})

	// P1 #6
	writeRepoFile(t, repo, "btimpl/impl.go", "package btimpl\n\ntype Impl struct{}\nfunc New() *Impl { return &Impl{} }\nfunc (*Impl) Run() int { return 2 }\n")
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #6 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usebtdst"}, got)

	// P1 #7 (跨包)
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "embbase/base.go", "package embbase\n\ntype Base struct{}\nfunc (Base) Do() int { return 2 }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #7 cross-pkg failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useemb"}, got)

	// P1 #7 (同包)
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "embsame/same.go", "package embsame\n\ntype Base struct{}\nfunc (Base) Do() int { return 2 }\ntype Child struct{ Base }\nfunc (Child) Extra() int { return 1 }\ntype Service interface { Do() int; Extra() int }\nfunc Exec(s Service) int { return s.Do() }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #7 intra-pkg failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useembsame"}, got)

	// P1 #8(a): gen.go (*Query).Begin -> (*Query).StartTx
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "internal/dao/query/gen.go", `package query

import "example.com/app/qhelper"

type Query struct {
	User  user
	Order order
}
type QueryTx struct{ *Query }
func Use() *Query { return &Query{User: user{}, Order: order{}} }
func (q *Query) clone() *Query { _ = qhelper.Opt(); return q }
func (q *Query) Begin() *QueryTx { _ = 1; return &QueryTx{Query: q.clone()} }
func (q *Query) StartTx() *QueryTx { return q.Begin() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #8(a) failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useqtx"}, got)

	// P1 #8(b): 跨包修改 qhelper.Opt 命中 (*Query).clone 不得串污 ./usequsr
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "qhelper/helper.go", "package qhelper\n\nfunc Opt() int { return 2 }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #8(b) failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useqtx"}, got)

	// P1 #12(a) + (b)
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "defimpl/impl.go", `package defimpl

import "example.com/app/defbase"

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Run() int { return 2 }

type Child struct{ defbase.Base }
func (c *Child) Execute() int { return c.R.Run() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #12 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usedefchild", "./usedefiface"}, got)

	// P1 #13: 新增 json tag 字段必须经 UserRepo.Dump -> compiface.Serializer 命中 ./compsvc，
	// 而非仅因 TableName 误触发隐式方法；同时验证修改无 tag 字段时不因 TableName 误打 ./compunrel。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "compent/entity.go", `package compent

type User struct {
	ID   int
	Name string `+"`json:\"name\"`"+`
}
func (*User) TableName() string { return "users" }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #13 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./compsvc", "./compunrel"}, got)

	// 无 tag 新增可比导出字段不应通过 TableName 隐式扩散到仅持有指针但不读新字段的 ./compunrel。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "compent/entity.go", `package compent

type User struct {
	ID  int
	Age int
}
func (*User) TableName() string { return "users" }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #13 TableName precision failed: %v", err)
	}
	assertEqualSlice(t, nil, got)
}

func testPass8SideEffectsImportsAndLiterals(t *testing.T) {
	seBase := `package sepkg

type Cfg struct {
	V int
	M map[string]int
}

var (
	pkgMap    = map[string]int{}
	pkgAny    any = map[string]int{}
	pkgSlices = [][]int{{1}}
	pkgPtrMap = map[*Cfg]int{}
	pkgChan   = make(chan int, 1)
)

func mutInIf(ok bool) int {
	var m map[string]int
	if ok {
		m = pkgMap
	}
	m["k"] = 1
	return 1
}
func put(m map[string]int) int { m["k"] = 1; return 1 }
func mutViaParam() int { return put(pkgMap) }
func getMap() map[string]int { return pkgMap }
func mutViaCall() int { getMap()["k"] = 1; return 1 }
func mutViaGetterLocal() int { m := getMap(); m["k"] = 1; return 1 }
func mutViaTypeAssert() int { pkgAny.(map[string]int)["k"] = 1; return 1 }
func mutRangeAssign() int {
	var item []int
	for _, item = range pkgSlices {
		item[0] = 99
	}
	return 1
}
func mutRangeKey() int {
	for k := range pkgPtrMap {
		k.V = 99
	}
	return 1
}
func pureValStruct(c Cfg) int { c.V = 2; return c.V }
`
	seVars := "var V1 = mutInIf(true)\nvar V2 = mutViaParam()\nvar V3 = mutViaCall()\nvar V4 = mutViaGetterLocal()\nvar V5 = mutViaTypeAssert()\nvar V6 = mutRangeAssign()\nvar V7 = mutRangeKey()\nvar V8 = <-pkgChan\nvar PureV = pureValStruct(Cfg{})\n"

	repo := initTestGitRepo(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.27\n",
		"sepkg/se.go":            seBase + seVars,
		"useseblank/use_test.go": "package useseblank\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/sepkg\"\n)\n\nfunc TestSE(t *testing.T) {}\n",
		// P1 #10: import 遮蔽/解除遮蔽同包符号。
		"other/other.go":  "package other\n\nfunc Run() int { return 1 }\n",
		"other2/other.go": "package other2\n\nfunc Run() int { return 2 }\n",
		"shadowpkg/a.go": `package shadowpkg

type localImpl struct{}
func (localImpl) Run() int { return 1 }
var foo = localImpl{}
var bar = localImpl{}
`,
		"shadowpkg/b.go": `package shadowpkg

import foo "example.com/app/other"

func Call() int { return foo.Run() }
func CallBar() int { return bar.Run() }
`,
		"useshadow/use_test.go": `package useshadow

import (
	"testing"
	"example.com/app/shadowpkg"
)

func TestShadow(t *testing.T) { _ = shadowpkg.Call() }
`,
		"useshadowbar/use_test.go": `package useshadowbar

import (
	"testing"
	"example.com/app/shadowpkg"
)

func TestShadowBar(t *testing.T) { _ = shadowpkg.CallBar() }
`,
		// P1 #11: 定义结构体类型与泛型容器的无键复合字面量。
		"litmodel/model.go":   "package litmodel\n\ntype Pair struct{ A int; B string }\n",
		"litalias/def.go":     "package litalias\n\nimport \"example.com/app/litmodel\"\n\ntype MyPair litmodel.Pair\n",
		"usedef/use_test.go":  "package usedef\n\nimport (\n\t\"testing\"\n\t\"example.com/app/litalias\"\n)\n\nfunc TestDef(t *testing.T) { _ = litalias.MyPair{1, \"x\"} }\n",
		"litlist/list.go":     "package litlist\n\ntype List[T any] []T\n",
		"uselist/use_test.go": "package uselist\n\nimport (\n\t\"testing\"\n\t\"example.com/app/litlist\"\n\t\"example.com/app/litmodel\"\n)\n\nfunc TestList(t *testing.T) { _ = litlist.List[litmodel.Pair]{{1, \"x\"}} }\n",
	})

	// P1 #9: 逐一验证 8 种副作用模式命中空白导入方，以及 pureValStruct 保持纯净。
	for _, tc := range []struct {
		name     string
		oldLine  string
		newLine  string
		wantHits []string
	}{
		{"mut_in_if", "var V1 = mutInIf(true)", "var V1 = 0", []string{"./useseblank"}},
		{"mut_via_param", "var V2 = mutViaParam()", "var V2 = 0", []string{"./useseblank"}},
		{"mut_via_call", "var V3 = mutViaCall()", "var V3 = 0", []string{"./useseblank"}},
		{"mut_via_getter_local", "var V4 = mutViaGetterLocal()", "var V4 = 0", []string{"./useseblank"}},
		{"mut_via_type_assert", "var V5 = mutViaTypeAssert()", "var V5 = 0", []string{"./useseblank"}},
		{"mut_range_assign", "var V6 = mutRangeAssign()", "var V6 = 0", []string{"./useseblank"}},
		{"mut_range_key", "var V7 = mutRangeKey()", "var V7 = 0", []string{"./useseblank"}},
		{"var_chan_recv", "var V8 = <-pkgChan", "var V8 = 0", []string{"./useseblank"}},
		{"pure_val_struct", "var PureV = pureValStruct(Cfg{})", "var PureV = 0", nil},
	} {
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "sepkg/se.go", seBase+strings.Replace(seVars, tc.oldLine, tc.newLine, 1))
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #9 %s failed: %v", tc.name, err)
		}
		assertEqualSlice(t, tc.wantHits, got)
	}

	// P1 #10(a): 删除遮蔽同包 var foo 的 import 行必须命中 ./useshadow（不误打 ./useshadowbar）。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "shadowpkg/b.go", "package shadowpkg\n\nfunc Call() int { return foo.Run() }\nfunc CallBar() int { return bar.Run() }\n")
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #10 unshadow failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useshadow"}, got)

	// P1 #10(b): 新增遮蔽同包 var bar 的 import 行必须命中 ./useshadowbar（不误打 ./useshadow）。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "shadowpkg/b.go", "package shadowpkg\n\nimport (\n\tfoo \"example.com/app/other\"\n\tbar \"example.com/app/other2\"\n)\n\nfunc Call() int { return foo.Run() }\nfunc CallBar() int { return bar.Run() }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #10 shadow failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useshadowbar"}, got)

	// P1 #11: 给 litmodel.Pair 追加导出字段 C int，必须同时命中 ./usedef 与 ./uselist。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "litmodel/model.go", "package litmodel\n\ntype Pair struct{ A int; B string; C int }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P1 #11 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usedef", "./uselist"}, got)
}

func testPass8P2PrecisionAndEdgeCases(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		// P2 #1: 结构体含 io.Writer 字段不应匹配无关方法 Delete。
		"p2ext/ext.go": `package p2ext

import "io"

type Other struct{}
func (*Other) Delete() int { return 1 }

type WriterSvc struct{ W io.Writer }
func (*WriterSvc) Delete() int { return 1 }
func (s *WriterSvc) WriteData(b []byte) (int, error) { return s.W.Write(b) }
`,
		"usewritersvc/use_test.go": `package usewritersvc

import (
	"testing"
	"example.com/app/p2ext"
)

func TestDel(t *testing.T) { var s p2ext.WriterSvc; _ = s.Delete() }
`,
		// P2 #2: 非 GORM 签名的 BeforeCreate 不应视为隐式方法。
		"p2hook/hook.go": `package p2hook

type Model struct{}
func (*Model) BeforeCreate(name string) error { return nil }
`,
		"usehook/use_test.go": `package usehook

import (
	"testing"
	"example.com/app/p2hook"
)

func TestHook(t *testing.T) { var _ *p2hook.Model }
`,
		// P2 #3: 纯标准库嵌入/别名接口。
		"p2std/std.go": `package p2std

import "io"

type MyReader interface{ io.Reader }
type Buf struct{}
func NewBuf() *Buf { return &Buf{} }
func (*Buf) Read(p []byte) (int, error) { return 0, nil }
func Consume(r MyReader) int { var b [1]byte; n, _ := r.Read(b[:]); return n }
`,
		"usestd/use_test.go": `package usestd

import (
	"testing"
	"example.com/app/p2std"
)

func TestStd(t *testing.T) { _ = p2std.Consume(nil) }
`,
		// P2 #4: 泛型类型别名与内联本地接口嵌入规范化签名匹配。
		"p2gen/gen.go": "package p2gen\n\ntype Pair[T any] struct{ V T }\n",
		"p2alias/alias.go": `package p2alias

import "example.com/app/p2gen"

type Pair[T any] = p2gen.Pair[T]
type LocalToken interface{ Token() }
type Consumer interface {
	Handle(p Pair[int], t interface{ LocalToken }) int
}
`,
		"p2genimpl/impl.go": `package p2genimpl

import (
	"example.com/app/p2alias"
	"example.com/app/p2gen"
)

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Handle(p p2gen.Pair[int], t interface{ p2alias.LocalToken }) int { return p.V }
func Get() p2alias.Consumer { return New() }
`,
		"usep2gen/use_test.go": `package usep2gen

import (
	"testing"
	"example.com/app/p2alias"
)

func TestGen(t *testing.T) { var c p2alias.Consumer; _ = c.Handle(p2alias.Pair[int]{}, nil) }
`,
		// P2 #5: 结构体含内联接口字段且由自由函数访问。
		"p2inline/inline.go": `package p2inline

type Impl struct{}
func (*Impl) Run() int { return 1 }
`,
		"p2inlineuse/use.go": `package p2inlineuse

import "example.com/app/p2inline"

type InlineSvc struct{ R interface{ Run() int } }
func RunInline(s *InlineSvc) int { return s.R.Run() }
func Keep() *p2inline.Impl { return &p2inline.Impl{} }
`,
		"useinline/use_test.go": `package useinline

import (
	"testing"
	"example.com/app/p2inlineuse"
)

func TestInline(t *testing.T) { _ = p2inlineuse.RunInline(nil) }
`,
		// P2 #6: 外部测试包 package p2exttest_test 经 consumer 调用自身接口。
		"p2extiface/iface.go": "package p2extiface\n\ntype Runner interface{ Run() int }\n",
		"p2extimpl/impl.go": `package p2extimpl

import "example.com/app/p2extiface"

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Run() int { return 1 }
var _ p2extiface.Runner = (*Impl)(nil)
`,
		"p2extcons/cons.go": `package p2extcons

import "example.com/app/p2extiface"

type Svc struct{ r p2extiface.Runner }
func NewSvc() *Svc { return &Svc{} }
func (s *Svc) Get() p2extiface.Runner { return s.r }
`,
		"p2extiface/iface_test.go": `package p2extiface_test

import (
	"testing"
	"example.com/app/p2extcons"
)

func TestExt(t *testing.T) { _ = p2extcons.NewSvc().Get().Run() }
`,
		// P2 #7: 菱形嵌入 BFS 深度优先提升（浅层 Left.M() string 优先于深层 Right.Base.M() int）。
		"p2bfs/bfs.go": `package p2bfs

type Base struct{}
func (Base) M() int { return 1 }

type Right struct{ Base }
type Left struct{ Base }
func (Left) M() string { return "a" }

type Child struct {
	Right
	Left
}

type StrIface interface{ M() string }
type IntIface interface{ M() int }

func CallStr(s StrIface) string { return s.M() }
func CallInt(i IntIface) int { return i.M() }
`,
		"usebfsstr/use_test.go": `package usebfsstr

import (
	"testing"
	"example.com/app/p2bfs"
)

func TestStr(t *testing.T) { _ = p2bfs.CallStr(nil) }
`,
		"usebfsint/use_test.go": `package usebfsint

import (
	"testing"
	"example.com/app/p2bfs"
)

func TestInt(t *testing.T) { _ = p2bfs.CallInt(nil) }
`,
		// P2 #8: 跨包 func -> type 后未改动中间包仍向上下游空白导入方传播 init 副作用。
		"p2ftA/a.go": `package p2ftA

var g = 0
func Tag(v int) int { g = v; return v }
`,
		"p2ftB/b.go": `package p2ftB

import "example.com/app/p2ftA"

var V = p2ftA.Tag(1)
`,
		"p2ftC/c_test.go": `package p2ftC

import (
	"testing"
	_ "example.com/app/p2ftB"
)

func TestC(t *testing.T) {}
`,
	})

	// P2 #1: 修改 Other.Delete() 不应误命中持有 io.Writer 字段的 WriterSvc.Delete()。
	writeRepoFile(t, repo, "p2ext/ext.go", `package p2ext

import "io"

type Other struct{}
func (*Other) Delete() int { return 2 }

type WriterSvc struct{ W io.Writer }
func (*WriterSvc) Delete() int { return 1 }
func (s *WriterSvc) WriteData(b []byte) (int, error) { return s.W.Write(b) }
`)
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #1 failed: %v", err)
	}
	assertEqualSlice(t, nil, got)

	// P2 #2: 修改非 GORM 签名的 BeforeCreate(name string) 不应误打未调用它的 ./usehook。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "p2hook/hook.go", "package p2hook\n\ntype Model struct{}\nfunc (*Model) BeforeCreate(name string) error { _ = name; return nil }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #2 failed: %v", err)
	}
	assertEqualSlice(t, nil, got)

	// P2 #3: 修改 Buf.Read 必须经纯标准库嵌入接口 MyReader 命中 ./usestd。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "p2std/std.go", `package p2std

import "io"

type MyReader interface{ io.Reader }
type Buf struct{}
func NewBuf() *Buf { return &Buf{} }
func (*Buf) Read(p []byte) (int, error) { return 1, nil }
func Consume(r MyReader) int { var b [1]byte; n, _ := r.Read(b[:]); return n }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #3 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usestd"}, got)

	// P2 #4: 泛型类型别名与内联本地嵌入接口规范化签名匹配。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "p2genimpl/impl.go", `package p2genimpl

import (
	"example.com/app/p2alias"
	"example.com/app/p2gen"
)

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Handle(p p2gen.Pair[int], t interface{ p2alias.LocalToken }) int { return p.V + 1 }
func Get() p2alias.Consumer { return New() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #4 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usep2gen"}, got)

	// P2 #5: 结构体含内联接口字段且由自由函数调用。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "p2inline/inline.go", "package p2inline\n\ntype Impl struct{}\nfunc (*Impl) Run() int { return 2 }\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #5 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./useinline"}, got)

	// P2 #6: 外部测试包 p2extiface_test 经 p2extcons.Svc.Get 调用 Runner.Run。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "p2extimpl/impl.go", `package p2extimpl

import "example.com/app/p2extiface"

type Impl struct{}
func New() *Impl { return &Impl{} }
func (*Impl) Run() int { return 2 }
var _ p2extiface.Runner = (*Impl)(nil)
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #6 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./p2extiface"}, got)

	// P2 #7: 菱形嵌入 BFS 深度优先提升：修改 Left.M() string 命中 ./usebfsstr，不误打 ./usebfsint。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "p2bfs/bfs.go", `package p2bfs

type Base struct{}
func (Base) M() int { return 1 }

type Right struct{ Base }
type Left struct{ Base }
func (Left) M() string { return "b" }

type Child struct {
	Right
	Left
}

type StrIface interface{ M() string }
type IntIface interface{ M() int }

func CallStr(s StrIface) string { return s.M() }
func CallInt(i IntIface) int { return i.M() }
`)
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #7 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./usebfsstr"}, got)

	// P2 #8: 跨包 func -> type 必须经未改动中间包 p2ftB 命中空白导入方 ./p2ftC。
	resetGitRepo(t, repo)
	writeRepoFile(t, repo, "p2ftA/a.go", "package p2ftA\n\ntype Tag int\n")
	got, err = runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("P2 #8 failed: %v", err)
	}
	assertEqualSlice(t, []string{"./p2ftC"}, got)
}

// TestImpactPass9SoundnessAndPrecision 回归覆盖 Pass-9 全部 24 项发现（P0 #1-#4、P1 #5-#22、P2 #23-#24）与 go.mod indirect 提升不误爆。
func TestImpactPass9SoundnessAndPrecision(t *testing.T) {
	t.Run("side_effects_P0_1_2_P1_8_9_10_11_P2_23", func(t *testing.T) {
		const seGoSrc = `package se

import "example.com/app/gstate"

type Inner struct{ V int }
type InnerPtr = *Inner
type Cfg struct {
	V int
	P InnerPtr
	M map[string]int
}

var localGlobal = 0
var localMap = map[string]int{}
var localInner = Inner{}
var localCfg = Cfg{P: &localInner, M: localMap}
var localSlice = []int{1, 2}
var localBox = Inner{}

// P0 #1: 跨包全局变量写与别名
func setCrossGlobal() int { gstate.Global = 42; return 1 }
func mutCrossMap() int { m := gstate.GlobalMap; m["k"] = 1; return 1 }
func rangeCrossGlobal() int { for _, gstate.Global = range []int{1} {}; return 1 }

// P1 #8: 命名返回值裸 return
func getNamedMap() (res map[string]int) { res = localMap; return }
func mutNamedRet() int { m := getNamedMap(); m["k"] = 1; return 1 }

// P1 #9: 值传递结构体内的指针/map 字段与指针别名；纯值字段仍为纯函数
func mutStructPtr(c Cfg) int { c.P.V = 99; return 1 }
func mutStructMap(c Cfg) int { m := c.M; m["k"] = 1; return 1 }
func mutAliasPtr(p InnerPtr) int { p.V = 99; return 1 }
func pureByVal(c Cfg) int { c.V = 2; return c.V }

// P1 #10: SliceExpr 与 (&x).F
func mutSliceExpr() int { s := localSlice; s[:1][0] = 7; return 1 }
func mutAddrExpr() int { (&localBox).V = 5; return 1 }

// P1 #11: 循环携带与 goto 向后别名
func mutForLoop() int {
	var m map[string]int
	for i := 0; i < 2; i++ {
		if m != nil {
			m["k"] = i
		}
		m = localMap
	}
	return 1
}
func mutGotoLoop() int {
	var m map[string]int
	done := false
again:
	if m != nil {
		m["k"] = 1
		return 1
	}
	if !done {
		done = true
		m = localMap
		goto again
	}
	return 0
}

// P2 #23: 并行赋值顺序与局部遮蔽
func pureParallelSwap() int {
	clean := map[string]int{}
	a, b := localMap, clean
	_ = a
	b["k"] = 1
	return 1
}
func impureParallelSwap() int {
	clean := map[string]int{}
	a, b := clean, localMap
	a, b = b, a
	a["k"] = 1
	_ = b
	return 1
}
func impureShadowedBuiltin() int {
	len := func([]int) int { localGlobal = 9; return 1 }
	return len(nil)
}

var V1 = setCrossGlobal()
var V2 = mutCrossMap()
var V3 = rangeCrossGlobal()
var V4 = mutNamedRet()
var V5 = mutStructPtr(localCfg)
var V6 = mutStructMap(localCfg)
var V7 = mutAliasPtr(&localInner)
var V8 = mutSliceExpr()
var V9 = mutAddrExpr()
var V10 = mutForLoop()
var V11 = mutGotoLoop()
var V12 = impureParallelSwap()
var V13 = impureShadowedBuiltin()
var VPureVal = pureByVal(localCfg)
var VPureSwap = pureParallelSwap()
`
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n\nrequire github.com/acme/dep v1.0.0 // indirect\n",
			"gstate/state.go": `package gstate

var Global = 0
var GlobalMap = map[string]int{}
var GlobalSlice = []int{1, 2}
type Box struct{ V int }
var GlobalBox = Box{}
`,
			"se/se.go": seGoSrc,
			"sedot/dot.go": `package sedot

import . "example.com/app/gstate"

func setDot() int { Global = 99; return 1 }
var VDot = setDot()
`,
			"serem/helper.go": `package serem

var g = 0
func helper() int { g = 1; return 1 }
`,
			"serem/vars.go": `package serem

var V = helper()
`,
			"ftcrossA/a.go": `package ftcrossA

func Tag(x int) int { return x }
`,
			"ftcrossB/b.go": `package ftcrossB

import "example.com/app/ftcrossA"

func wrap() int { return int(ftcrossA.Tag(1)) }
var V = wrap()
`,
			"usese/use_test.go":      "package usese\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/se\"\n)\n\nfunc TestSE(t *testing.T) {}\n",
			"usesedot/use_test.go":   "package usesedot\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/sedot\"\n)\n\nfunc TestDot(t *testing.T) {}\n",
			"useserem/use_test.go":   "package useserem\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/serem\"\n)\n\nfunc TestRem(t *testing.T) {}\n",
			"useftcross/use_test.go": "package useftcross\n\nimport (\n\t\"testing\"\n\t_ \"example.com/app/ftcrossB\"\n)\n\nfunc TestFT(t *testing.T) {}\n",
			"usedep/use_test.go":     "package usedep\n\nimport \"testing\"\n\nfunc TestDep(t *testing.T) {}\n",
		})

		// 验证 go.mod 仅移除 // indirect 不触发依赖变更误爆。
		writeRepoFile(t, repo, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire github.com/acme/dep v1.0.0\n")
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("go.mod indirect promote failed: %v", err)
		}
		assertEqualSlice(t, nil, got)

		// 验证所有 13 个有副作用 var（P0 #1, P1 #8/#9/#10/#11, P2 #23）修改为常量均命中空白导入方 ./usese。
		impureLines := []string{
			"var V1 = setCrossGlobal()",
			"var V2 = mutCrossMap()",
			"var V3 = rangeCrossGlobal()",
			"var V4 = mutNamedRet()",
			"var V5 = mutStructPtr(localCfg)",
			"var V6 = mutStructMap(localCfg)",
			"var V7 = mutAliasPtr(&localInner)",
			"var V8 = mutSliceExpr()",
			"var V9 = mutAddrExpr()",
			"var V10 = mutForLoop()",
			"var V11 = mutGotoLoop()",
			"var V12 = impureParallelSwap()",
			"var V13 = impureShadowedBuiltin()",
		}
		for _, oldLine := range impureLines {
			resetGitRepo(t, repo)
			name := strings.Fields(oldLine)[1]
			updated := strings.Replace(seGoSrc, oldLine, "var "+name+" = 0", 1)
			writeRepoFile(t, repo, "se/se.go", updated)
			got, err = runImpact(repo, "HEAD", modeTest, false, false)
			if err != nil {
				t.Fatalf("%s failed: %v", name, err)
			}
			assertEqualSlice(t, []string{"./usese"}, got)
		}

		// 验证纯值字段修改与并行赋值纯分支不触发 initChanged。
		for _, oldLine := range []string{"var VPureVal = pureByVal(localCfg)", "var VPureSwap = pureParallelSwap()"} {
			resetGitRepo(t, repo)
			name := strings.Fields(oldLine)[1]
			updated := strings.Replace(seGoSrc, oldLine, "var "+name+" = 0", 1)
			writeRepoFile(t, repo, "se/se.go", updated)
			got, err = runImpact(repo, "HEAD", modeTest, false, false)
			if err != nil {
				t.Fatalf("%s failed: %v", name, err)
			}
			assertEqualSlice(t, nil, got)
		}

		// P0 #1 dot-import 全局写。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "sedot/dot.go", "package sedot\n\nimport . \"example.com/app/gstate\"\n\nfunc setDot() int { Global = 99; return 1 }\nvar VDot = 0\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("dot global write failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usesedot"}, got)

		// P0 #2 去除本地 helper 副作用，未改动的 vars.go（var V = helper()）仍触发 initChanged。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "serem/helper.go", "package serem\n\nvar g = 0\nfunc helper() int { _ = g; return 1 }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("remove local helper side effect failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useserem"}, got)

		// P0 #2 + P1 #19 跨文件 func -> type 经未改动中间包本地 helper 命中空白导入方 ./useftcross。
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "ftcrossA/a.go", "package ftcrossA\n")
		writeRepoFile(t, repo, "ftcrossA/b.go", "package ftcrossA\n\ntype Tag int\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("cross-file func->type via local helper failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useftcross"}, got)
	})

	t.Run("interfaces_slots_embeds_aliases_and_precision_P0_3_4_P1_5_to_22_P2_24", func(t *testing.T) {
		repo := initTestGitRepo(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.27\n",
			// P0 #3, P0 #4, P1 #5: 多跳函数/方法链 + 同包 helper + setter 注入字段
			"repoif/if.go": `package repoif

type Repo interface{ Exec() int }
`,
			"leaf/leaf.go": `package leaf

import "example.com/app/repoif"

func RunLeaf(r repoif.Repo) int { return r.Exec() }
`,
			"mid/mid.go": `package mid

import (
	"example.com/app/leaf"
	"example.com/app/repoif"
)

type Holder struct{ r repoif.Repo }
func (h *Holder) SetRepo(r repoif.Repo) { h.r = r }
func (h *Holder) Run() int { return leaf.RunLeaf(h.r) }

type Svc struct{ h *Holder }
func NewSvc() *Svc { return &Svc{h: &Holder{}} }
func (s *Svc) GetHolder() *Holder { return s.h }
func Forward(r repoif.Repo) int { return leaf.RunLeaf(r) }
`,
			"impl/impl.go": `package impl

import "example.com/app/mid"

type Impl struct{}
func (*Impl) Exec() int { return 1 }
func wireLocal(x *Impl) int {
	h := mid.NewSvc().GetHolder()
	h.SetRepo(x)
	return h.Run()
}
func Boot() int { return wireLocal(&Impl{}) }
`,
			"useleaf/use_test.go": `package useleaf

import (
	"testing"
	"example.com/app/leaf"
)

func TestLeaf(t *testing.T) { _ = leaf.RunLeaf }
`,
			// P1 #7: 仅测试 DI 装配命中 ./diwire，绝不污染无关包 ./othercaller
			"tiface/if.go": `package tiface

type Store interface{ Get() int }
`,
			"tsvc/svc.go": `package tsvc

import "example.com/app/tiface"

type Svc struct{ s tiface.Store }
func New(s tiface.Store) *Svc { return &Svc{s: s} }
func (v *Svc) Read() int { return v.s.Get() }
`,
			"timpl/impl.go": `package timpl

type Mem struct{}
func (*Mem) Get() int { return 1 }
`,
			"diwire/wire_test.go": `package diwire

import (
	"testing"
	"example.com/app/timpl"
	"example.com/app/tsvc"
)

func TestBoot(t *testing.T) { _ = tsvc.New(&timpl.Mem{}).Read() }
`,
			"othercaller/other_test.go": `package othercaller

import (
	"testing"
	"example.com/app/tsvc"
)

type stub struct{}
func (stub) Get() int { return 0 }
func TestOther(t *testing.T) { _ = tsvc.New(stub{}).Read() }
`,
			// P1 #6 & #20: 跨包别名嵌入 + 先非嵌入后嵌入顺序无关
			"embbase/base.go": `package embbase

type Base struct{}
func (*Base) Ping() int { return 1 }
`,
			"embalias/alias.go": `package embalias

import "example.com/app/embbase"

type Alias = embbase.Base
`,
			"embchild/child.go": `package embchild

import "example.com/app/embalias"

type Pinger interface{ Ping() int }
type Child struct{ embalias.Alias }
func Touch(c *Child) *Child { return c }
func Invoke(p Pinger) int { return p.Ping() }
`,
			"useemb/use_test.go": `package useemb

import (
	"testing"
	"example.com/app/embchild"
)

func TestEmb(t *testing.T) { _ = embchild.Invoke(nil) }
`,
			// P1 #12 & #13: build-tag 菱形接口变体 + 泛型嵌入接口
			"btbase/base.go": `package btbase

type Inner[T any] interface{ Put(T) }
type Outer[T any] interface{ Inner[[]T] }
`,
			"btmid/mid_linux.go": `//go:build linux

package btmid

import "example.com/app/btbase"

type Mid interface {
	btbase.Outer[int]
	LinuxOnly() int
}
`,
			"btmid/mid_darwin.go": `//go:build darwin

package btmid

import "example.com/app/btbase"

type Mid interface {
	btbase.Outer[int]
	DarwinOnly() int
}
`,
			"btuse/use.go": `package btuse

import "example.com/app/btmid"

type Impl struct{}
func (*Impl) Put([]int) {}
func (*Impl) LinuxOnly() int { return 1 }
func (*Impl) DarwinOnly() int { return 1 }
func Run(m btmid.Mid) { m.Put(nil) }
`,
			"usebt/use_test.go": `package usebt

import (
	"testing"
	"example.com/app/btuse"
)

func TestBT(t *testing.T) { btuse.Run(nil) }
`,
			// P1 #14: 同声明多内联接口不合并
			"multiinline/m.go": `package multiinline

type OnlyReader struct{}
func (*OnlyReader) Read() int { return 1 }

func Dual(a interface{ Read() int }, b interface{ Close() int }) int {
	return a.Read() + b.Close()
}
func OnlyClose(b interface{ Close() int }) int { return b.Close() }
`,
			"usedual/use_test.go": `package usedual

import (
	"testing"
	"example.com/app/multiinline"
)

func TestDual(t *testing.T) { _ = multiinline.Dual(nil, nil) }
`,
			"useclose/use_test.go": `package useclose

import (
	"testing"
	"example.com/app/multiinline"
)

func TestClose(t *testing.T) { _ = multiinline.OnlyClose(nil) }
`,
			// P1 #15: 嵌入 stdlib io.Reader 接口字段转发
			"stdwrap/wrap.go": `package stdwrap

import "io"

type MyBuf struct{}
func (*MyBuf) Read(p []byte) (int, error) { return 0, nil }

type Wrap struct{ io.Reader }
func Consume(r io.Reader) int { var b [1]byte; n, _ := r.Read(b[:]); return n }
func Run() int { return Consume(Wrap{Reader: &MyBuf{}}) }
`,
			"usestdwrap/use_test.go": `package usestdwrap

import (
	"testing"
	"example.com/app/stdwrap"
)

func TestWrap(t *testing.T) { _ = stdwrap.Run() }
`,
			// P1 #16: os.FileInfo == io/fs.FileInfo 别名与 fmt.Scanner 隐式 Scan
			"fspkg/fs.go": `package fspkg

import (
	"fmt"
	"io/fs"
	"os"
)

type StatIface interface{ Stat() (fs.FileInfo, error) }
type MyFS struct{}
func (*MyFS) Stat() (os.FileInfo, error) { return nil, nil }
func CallStat(s StatIface) error { _, err := s.Stat(); return err }

type CustomScan struct{}
func (*CustomScan) Scan(st fmt.ScanState, verb rune) error { return nil }
`,
			"usefs/use_test.go": `package usefs

import (
	"testing"
	"example.com/app/fspkg"
)

func TestFS(t *testing.T) { _ = fspkg.CallStat(nil) }
`,
			"usescan/use_test.go": `package usescan

import (
	"fmt"
	"testing"
	"example.com/app/fspkg"
)

func TestScan(t *testing.T) { var c fspkg.CustomScan; _, _ = fmt.Sscan("x", &c) }
`,
			// P1 #17: 无类型常量被 import 别名遮蔽/取消遮蔽
			"cother/o.go": `package cother

const Val = 1
`,
			"cshadow/c.go": `package cshadow

const cother = 10
func Get() int { return cother }
`,
			"usecshadow/use_test.go": `package usecshadow

import (
	"testing"
	"example.com/app/cshadow"
)

func TestC(t *testing.T) { _ = cshadow.Get() }
`,
			// P1 #18: 自定义切片容器中的未命名键结构体字面量
			"litmodel/m.go": `package litmodel

type Pair struct {
	A int
	B string
}
`,
			"litlist/l.go": `package litlist

import "example.com/app/litmodel"

type List[T any] []T
type PairList List[litmodel.Pair]
`,
			"uselit/use_test.go": `package uselit

import (
	"testing"
	"example.com/app/litlist"
)

func TestLit(t *testing.T) { _ = litlist.PairList{{1, "x"}} }
`,
			// P1 #22: 非导出非结构体类型变更传播 layoutChanged
			"unexp/u.go": `package unexp

type item int
type Box struct{ v item }
func (b Box) Show() item { return b.v }
`,
			"useunexp/use_test.go": `package useunexp

import (
	"testing"
	"example.com/app/unexp"
)

func TestU(t *testing.T) { var b unexp.Box; _ = b.Show() }
`,
			// P2 #24a: 仅测试导入 init 变化不污染其生产调用方
			"initsrc/s.go": `package initsrc

func init() {}
`,
			"testonlyimp/p.go": `package testonlyimp

func Stable() int { return 1 }
`,
			"testonlyimp/p_test.go": `package testonlyimp

import (
	"testing"
	_ "example.com/app/initsrc"
)

func TestP(t *testing.T) { _ = Stable() }
`,
			"downstreamofp/d_test.go": `package downstreamofp

import (
	"testing"
	"example.com/app/testonlyimp"
)

func TestD(t *testing.T) { _ = testonlyimp.Stable() }
`,
			// P2 #24b: recvUsedInBody 不误匹配 SelectorExpr.Sel / KeyValueExpr.Key / 遮蔽变量
			"tables/t.go": `package tables

const User = "users"
`,
			"modelu/u.go": `package modelu

import "example.com/app/tables"

type KV struct{ User int }
type User struct{ ID int }
func (u *User) TableName() string {
	_ = KV{User: 1}
	local := tables.User
	return local
}
`,
			"usemodelu/use_test.go": `package usemodelu

import (
	"testing"
	"example.com/app/modelu"
)

func TestU(t *testing.T) { var u modelu.User; _ = u.ID }
`,
			// P2 #24c: 跨文件移动未改方法、泛型接收者类型参数重命名与 byte->uint8 不污染 ownerType
			"genbox/a.go": `package genbox

type Box[T any] struct{ V T }
func (b *Box[T]) Get(x byte) T { _ = x; return b.V }
`,
			"genbox/b.go": `package genbox
`,
			"usegenboxtype/use_test.go": `package usegenboxtype

import (
	"testing"
	"example.com/app/genbox"
)

func TestTypeOnly(t *testing.T) { var b genbox.Box[int]; _ = b.V }
`,
			// P2 #24d: 不兼容签名的 Write(int) 不得误匹配 io.Writer
			"wprec/w.go": `package wprec

import "io"

type Other struct{}
func (*Other) Write(x int) int { return x }

type Svc struct{ W io.Writer }
func (s *Svc) Send(b []byte) (int, error) { return s.W.Write(b) }
`,
			"usewprec/use_test.go": `package usewprec

import (
	"testing"
	"example.com/app/wprec"
)

func TestW(t *testing.T) { var s wprec.Svc; _ = s.Send }
`,
		})

		// P0 #3, P0 #4, P1 #5: 修改 Impl.Exec 经同包 helper + 多跳链 + setter 命中 ./useleaf
		writeRepoFile(t, repo, "impl/impl.go", `package impl

import "example.com/app/mid"

type Impl struct{}
func (*Impl) Exec() int { return 2 }
func wireLocal(x *Impl) int {
	h := mid.NewSvc().GetHolder()
	h.SetRepo(x)
	return h.Run()
}
func Boot() int { return wireLocal(&Impl{}) }
`)
		got, err := runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P0 #3/#4/#5 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useleaf"}, got)

		// P1 #7: 仅测试 DI 装配只命中 ./diwire，不污染 ./othercaller
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "timpl/impl.go", "package timpl\n\ntype Mem struct{}\nfunc (*Mem) Get() int { return 2 }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #7 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./diwire"}, got)

		// P1 #6 & #20: 跨包别名嵌入提升 Ping
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "embbase/base.go", "package embbase\n\ntype Base struct{}\nfunc (*Base) Ping() int { return 2 }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #6/#20 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useemb"}, got)

		// P1 #12 & #13: build-tag 变体 + 泛型嵌入接口 Outer[int] -> Inner[[]int]
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "btuse/use.go", `package btuse

import "example.com/app/btmid"

type Impl struct{}
func (*Impl) Put(xs []int) { _ = len(xs) }
func (*Impl) LinuxOnly() int { return 1 }
func (*Impl) DarwinOnly() int { return 1 }
func Run(m btmid.Mid) { m.Put(nil) }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #12/#13 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usebt"}, got)

		// P1 #14: 同声明双内联接口隔离：修改 OnlyReader.Read 命中 ./usedual，不误打 ./useclose
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "multiinline/m.go", `package multiinline

type OnlyReader struct{}
func (*OnlyReader) Read() int { return 2 }

func Dual(a interface{ Read() int }, b interface{ Close() int }) int {
	return a.Read() + b.Close()
}
func OnlyClose(b interface{ Close() int }) int { return b.Close() }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #14 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usedual"}, got)

		// P1 #15: 嵌入 stdlib io.Reader 接口字段转发
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "stdwrap/wrap.go", `package stdwrap

import "io"

type MyBuf struct{}
func (*MyBuf) Read(p []byte) (int, error) { return len(p), nil }

type Wrap struct{ io.Reader }
func Consume(r io.Reader) int { var b [1]byte; n, _ := r.Read(b[:]); return n }
func Run() int { return Consume(Wrap{Reader: &MyBuf{}}) }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #15 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usestdwrap"}, got)

		// P1 #16a: os.FileInfo == io/fs.FileInfo
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "fspkg/fs.go", `package fspkg

import (
	"fmt"
	"io/fs"
	"os"
)

type StatIface interface{ Stat() (fs.FileInfo, error) }
type MyFS struct{}
func (*MyFS) Stat() (os.FileInfo, error) { return nil, os.ErrNotExist }
func CallStat(s StatIface) error { _, err := s.Stat(); return err }

type CustomScan struct{}
func (*CustomScan) Scan(st fmt.ScanState, verb rune) error { return nil }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #16a failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usefs"}, got)

		// P1 #16b: fmt.Scanner 隐式 Scan
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "fspkg/fs.go", `package fspkg

import (
	"fmt"
	"io/fs"
	"os"
)

type StatIface interface{ Stat() (fs.FileInfo, error) }
type MyFS struct{}
func (*MyFS) Stat() (os.FileInfo, error) { return nil, nil }
func CallStat(s StatIface) error { _, err := s.Stat(); return err }

type CustomScan struct{}
func (*CustomScan) Scan(st fmt.ScanState, verb rune) error { _ = verb; return nil }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #16b failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usescan"}, got)

		// P1 #17: 无类型常量被新增同名 import 遮蔽
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "cshadow/c.go", "package cshadow\n\nimport \"example.com/app/cother\"\n\nconst cother = 10\nfunc Get() int { return cother.Val }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #17 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./usecshadow"}, got)

		// P1 #18: 自定义泛型切片容器中的未命名键结构体字面量
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "litmodel/m.go", "package litmodel\n\ntype Pair struct {\n\tA int\n\tB string\n\tC int\n}\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #18 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./uselit"}, got)

		// P1 #22: 非导出非结构体类型变更传播到 Show() 调用方
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "unexp/u.go", "package unexp\n\ntype item string\ntype Box struct{ v item }\nfunc (b Box) Show() item { return b.v }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P1 #22 failed: %v", err)
		}
		assertEqualSlice(t, []string{"./useunexp"}, got)

		// P2 #24a: 仅测试导入 init 变化只命中 ./testonlyimp，绝不污染 ./downstreamofp
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "initsrc/s.go", "package initsrc\n\nvar x = 1\nfunc init() { x = 2 }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P2 #24a failed: %v", err)
		}
		assertEqualSlice(t, []string{"./testonlyimp"}, got)

		// P2 #24b: TableName 内仅出现 tables.User 与 KV{User: 1}，recvUsedInBody 必须为 false
		idx, err := buildRepoIndex(repo)
		if err != nil {
			t.Fatalf("P2 #24b buildRepoIndex failed: %v", err)
		}
		for _, dn := range idx.packages["example.com/app/modelu"].decls {
			if dn.kind == symMethod && dn.ownerType == "User" && dn.name == "TableName" && dn.recvUsedInBody {
				t.Fatalf("expected TableName recvUsedInBody == false")
			}
		}

		// P2 #24c: 跨文件移动方法 + [T]->[U] + byte->uint8 不污染仅引用 Box[int].V 的 ./usegenboxtype
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "genbox/a.go", "package genbox\n\ntype Box[T any] struct{ V T }\n")
		writeRepoFile(t, repo, "genbox/b.go", "package genbox\n\nfunc (b *Box[U]) Get(x uint8) U { _ = x; return b.V }\n")
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P2 #24c failed: %v", err)
		}
		assertEqualSlice(t, nil, got)

		// P2 #24d: Other.Write(int) 不得误匹配 io.Writer
		resetGitRepo(t, repo)
		writeRepoFile(t, repo, "wprec/w.go", `package wprec

import "io"

type Other struct{}
func (*Other) Write(x int) int { return x + 1 }

type Svc struct{ W io.Writer }
func (s *Svc) Send(b []byte) (int, error) { return s.W.Write(b) }
`)
		got, err = runImpact(repo, "HEAD", modeTest, false, false)
		if err != nil {
			t.Fatalf("P2 #24d failed: %v", err)
		}
		assertEqualSlice(t, nil, got)
	})
}

// sync.OnceValue 等包装器只在首次调用时执行被包装函数：修改被包装函数不应被当作包初始化副作用，
// 进而把仅通过类型别名导入该包的下游全部选中；真正调用到被包装函数的包仍须命中。
func TestSyncOnceWrappedVarIsNotInitSideEffect(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"price/price.go": `package price

import "sync"

type Price struct{ Credits int }

func Definitions() []Price { return []Price{{Credits: 20}} }

var defaultCatalog = sync.OnceValue(Definitions)

var onceValues = sync.OnceValues(func() (int, error) { return len(Definitions()), nil })

var onceFunc = sync.OnceFunc(func() { _ = Definitions() })

func Lookup() Price {
	onceFunc()
	_, _ = onceValues()
	return defaultCatalog()[0]
}
`,
		"alias/alias.go":          "package alias\n\nimport \"example.com/app/price\"\n\ntype Price = price.Price\n",
		"usealias/use_test.go":    "package usealias\n\nimport (\n\t\"testing\"\n\t\"example.com/app/alias\"\n)\n\nfunc TestAlias(t *testing.T) { var _ alias.Price }\n",
		"uselookup/use_test.go":   "package uselookup\n\nimport (\n\t\"testing\"\n\t\"example.com/app/price\"\n)\n\nfunc TestLookup(t *testing.T) { _ = price.Lookup() }\n",
		"useplainvar/var.go":      "package useplainvar\n\nimport \"example.com/app/price\"\n\nvar Snapshot = price.Definitions()\n",
		"useplainvar/var_test.go": "package useplainvar\n\nimport \"testing\"\n\nfunc TestSnapshot(t *testing.T) { _ = Snapshot }\n",
		"usesnapshot/use_test.go": "package usesnapshot\n\nimport (\n\t\"testing\"\n\t\"example.com/app/useplainvar\"\n)\n\nfunc TestUse(t *testing.T) { _ = useplainvar.Snapshot }\n",
	})

	writeRepoFile(t, repo, "price/price.go", `package price

import "sync"

type Price struct{ Credits int }

func Definitions() []Price { return []Price{{Credits: 21}} }

var defaultCatalog = sync.OnceValue(Definitions)

var onceValues = sync.OnceValues(func() (int, error) { return len(Definitions()), nil })

var onceFunc = sync.OnceFunc(func() { _ = Definitions() })

func Lookup() Price {
	onceFunc()
	_, _ = onceValues()
	return defaultCatalog()[0]
}
`)
	got, err := runImpact(repo, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("runImpact failed: %v", err)
	}
	// ./usealias 只引用类型别名，不应命中；./useplainvar 在包初始化阶段直接调用 Definitions()，其初始化副作用必须继续向导入方 ./usesnapshot 传播。
	assertEqualSlice(t, []string{"./uselookup", "./useplainvar", "./usesnapshot"}, got)
}

// 结果缓存：相同输入命中缓存（用篡改缓存内容的哨兵证明确实读取了缓存），任一源文件变化都会换键重新分析；
// lint-report 复用同一份缓存里的新增枚举常量。
func TestResultCacheReuseAndInvalidation(t *testing.T) {
	repo := initTestGitRepo(t, map[string]string{
		"go.mod":              "module example.com/app\n\ngo 1.27\n",
		"enums/enums.go":      "package enums\n\ntype Kind string\n\nconst KindA Kind = \"a\"\n",
		"use/use.go":          "package use\n\nimport \"example.com/app/enums\"\n\nfunc Is(k enums.Kind) bool { return k == enums.KindA }\n",
		"use/use_test.go":     "package use\n\nimport \"testing\"\n\nfunc TestIs(t *testing.T) { _ = Is(\"a\") }\n",
		"other/other.go":      "package other\n\nfunc Two() int { return 2 }\n",
		"other/other_test.go": "package other\n\nimport \"testing\"\n\nfunc TestTwo(t *testing.T) { _ = Two() }\n",
	})
	cache := newResultCache(t.TempDir(), false)

	writeRepoFile(t, repo, "enums/enums.go", "package enums\n\ntype Kind string\n\nconst (\n\tKindA Kind = \"a\"\n\tKindB Kind = \"b\"\n)\n")
	first, err := runImpactWithCache(repo, "HEAD", modeTest, false, false, cache)
	if err != nil {
		t.Fatalf("first run failed: %v", err)
	}
	assertEqualSlice(t, []string{"./use"}, first)

	changed, err := collectChangedFiles(repo, "HEAD")
	if err != nil {
		t.Fatalf("collect changed files: %v", err)
	}
	key, err := analysisCacheKey(repo, "HEAD", changed)
	if err != nil {
		t.Fatalf("cache key: %v", err)
	}
	cached, ok := cache.load(key)
	if !ok {
		t.Fatal("expected analysis result to be cached")
	}
	assertEqualSlice(t, []string{"KindB"}, cached.AddedEnumConsts)

	// 篡改缓存内容作为哨兵：命中时各模式必须直接返回缓存结果。
	cache.store(key, &analysisResult{Test: []string{"./sentinel"}, Downstream: []string{"./sentinel-downstream"}, AddedEnumConsts: []string{"Sentinel"}})
	again, err := runImpactWithCache(repo, "HEAD", modeTest, false, false, cache)
	if err != nil {
		t.Fatalf("cached run failed: %v", err)
	}
	assertEqualSlice(t, []string{"./sentinel"}, again)
	downstream, err := runImpactWithCache(repo, "HEAD", modeLintDownstream, false, false, cache)
	if err != nil {
		t.Fatalf("cached downstream failed: %v", err)
	}
	assertEqualSlice(t, []string{"./sentinel-downstream"}, downstream)
	added, err := addedEnumConstants(repo, "HEAD", cache)
	if err != nil {
		t.Fatalf("cached added enum constants failed: %v", err)
	}
	if _, found := added["Sentinel"]; !found || len(added) != 1 {
		t.Fatalf("lint-report must reuse cached enum constants, got %v", added)
	}

	// 修改未改动过的其他包也会改变指纹，必须重新分析而不是返回哨兵。
	writeRepoFile(t, repo, "other/other.go", "package other\n\nfunc Two() int { return 3 }\n")
	fresh, err := runImpactWithCache(repo, "HEAD", modeTest, false, false, cache)
	if err != nil {
		t.Fatalf("fresh run failed: %v", err)
	}
	assertEqualSlice(t, []string{"./other", "./use"}, fresh)

	// --no-cache 等价于 nil 缓存。
	if newResultCache("", true) != nil {
		t.Fatal("disabled cache must be nil")
	}
}
