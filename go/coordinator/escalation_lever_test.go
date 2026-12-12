package main

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// escalationLeverCheck is the function problem_escalate calls before it can ask the owner.
const escalationLeverCheck = "escalationLever"

// ownerQuestionSites: every function that sets DirectToOwner to true, by name. "escalation" marks the
// problem_escalate path: problemEscalateOp reaches those only after escalationLever (owner decision 3 of
// the delivery-flow brief, 2026-12-12). Every other entry is a question Fleet asks itself, not an agent's
// escalation, with the reason it reaches the owner. The inventory fails in both directions.
var ownerQuestionSites = map[string]string{
	"problemEscalateOp":            "escalation",
	"askProblemSiteAccess":         "escalation",
	"askDeliveryAuthority":         "escalation",
	"askWorkStallDecision":         "Fleet-generated: the work-stall escalation rule (fleet-system-management.md routing rule 5)",
	"escalateCriticalProblem":      "Fleet-generated: the critical SLA rule (fleet-system-management.md routing rule 7)",
	"deliveryRecoveryProblemWith":  "Fleet-generated: a closed or exhausted delivery's cancel or keep decision on the task",
	"reviewReplanEscalate":         "Fleet-generated: the bounded review-round exception (fleet-delivery-pipeline.md section 9)",
	"serviceGrantAskFrom":          "service_grant_ask: a grant lever by construction",
	"createDesignOffer":            "design_offer: the owner's design review, an owner setting",
	"configureProductChoice":       "question_ask productChoice: a product decision, not an owner lever",
	"configureOwnerQuestionAction": "question_ask ownerAction promote_visual_impact: an owner setting on a Fleet task",
	"configureTaskBlocker":         "question_ask blocker: a worker's question to its task director, outside problem_escalate",
}

func TestEscalationOwnerQuestionsNeedLever(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	positions := token.NewFileSet()
	decls := map[string]*ast.FuncDecl{}
	sites := map[string][]token.Pos{}
	type use struct {
		in  string
		pos token.Pos
	}
	uses := map[string][]use{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(positions, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if ast.IsGenerated(f) {
			continue
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if fn.Recv == nil {
				decls[fn.Name.Name] = fn
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.KeyValueExpr:
					if key, ok := x.Key.(*ast.Ident); ok && key.Name == "DirectToOwner" && astTrue(x.Value) {
						sites[fn.Name.Name] = append(sites[fn.Name.Name], x.Pos())
					}
				case *ast.AssignStmt:
					for i, lhs := range x.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "DirectToOwner" && i < len(x.Rhs) && astTrue(x.Rhs[i]) {
							sites[fn.Name.Name] = append(sites[fn.Name.Name], x.Pos())
						}
					}
				case *ast.Ident:
					uses[x.Name] = append(uses[x.Name], use{fn.Name.Name, x.Pos()})
				}
				return true
			})
		}
	}

	for _, name := range slices.Sorted(maps.Keys(sites)) {
		if _, ok := ownerQuestionSites[name]; !ok {
			t.Errorf("%s: %s sets DirectToOwner without an inventory entry: add it to ownerQuestionSites with its lever, or route it through problem_escalate",
				positions.Position(sites[name][0]), name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ownerQuestionSites)) {
		if len(sites[name]) == 0 {
			t.Errorf("remove stale ownerQuestionSites entry %s: it sets no DirectToOwner", name)
		}
	}

	op := decls["problemEscalateOp"]
	if op == nil {
		t.Fatal("problemEscalateOp not found")
	}
	// The check is a top-level statement of the op, so it runs before every later statement.
	var checked token.Pos
	for _, stmt := range op.Body.List {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && designCalleeName(call.Fun) == escalationLeverCheck && !checked.IsValid() {
				checked = stmt.Pos()
			}
			return !checked.IsValid()
		})
		if checked.IsValid() {
			break
		}
	}
	if !checked.IsValid() {
		t.Fatalf("problemEscalateOp calls %s in no top-level statement", escalationLeverCheck)
	}
	for _, pos := range sites["problemEscalateOp"] {
		if pos < checked {
			t.Errorf("%s: DirectToOwner before the lever check", positions.Position(pos))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ownerQuestionSites)) {
		if ownerQuestionSites[name] != "escalation" || name == "problemEscalateOp" {
			continue
		}
		if len(uses[name]) == 0 {
			t.Errorf("escalation site %s is never reached from problemEscalateOp", name)
		}
		for _, u := range uses[name] {
			if decls[name] != nil && u.pos == decls[name].Name.Pos() {
				continue
			}
			if u.in != "problemEscalateOp" || u.pos < checked {
				t.Errorf("%s: %s is reached from %s without the lever check first", positions.Position(u.pos), name, u.in)
			}
		}
	}
}

func astTrue(e ast.Expr) bool {
	id, ok := ast.Unparen(e).(*ast.Ident)
	return ok && id.Name == "true"
}

func TestEscalationWithoutLeverIsMissingOperation(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, bot, dutySession, dutyRun = "hello-world", "lever-duty", "lever-duty-session", "lever-duty-run"
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ($1,$2,$3)`, dutySession, project, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id)
		VALUES ($1,$2,'agent_run','running',$3,$4)`, dutyRun, project, dutySession, bot)
	raise := func(id string) {
		lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, project_id, text, owner_bot_id)
			VALUES ($1,$1,'test','test',$2,'Invented blocker',$3)`, id, project, bot)
	}
	escalate := func(args doc) (contract.ProblemEscalateReply, error) {
		duty := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
		duty.agent = "execution:" + dutyRun
		out, err := e.app.runOp(duty, "problem_escalate", jsonBytes(args), nil)
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		return out.(contract.ProblemEscalateReply), nil
	}
	questions := func(id string) (n int) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question q JOIN problem p ON q.id=p.question_id OR q.cause=p.cause
			WHERE p.id=$1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, tc := range []struct {
		name string
		args doc
	}{
		{"authority without lever", doc{"kind": "authority", "text": "Approve the missing review step."}},
		{"only-you without lever", doc{"kind": "only-you", "text": "Post the review for PR 2004."}},
		{"lever naming nothing", doc{"kind": "authority", "text": "Approve.", "lever": doc{"kind": "grant", "changes": "  "}}},
	} {
		id := "invented-lever-" + strings.ReplaceAll(tc.name, " ", "-")
		raise(id)
		tc.args["id"] = id
		_, err := escalate(tc.args)
		refusal, ok := errors.AsType[*HTTPError](err)
		if !ok || refusal.Code != 409 {
			t.Fatalf("%s: got %v, want 409", tc.name, err)
		}
		if reason, _ := refusal.Extra.(reasonExtra); reason.Reason != missingOperationReason {
			t.Errorf("%s: reason %+v, want %s", tc.name, refusal.Extra, missingOperationReason)
		}
		if n := questions(id); n != 0 {
			t.Errorf("%s: refused escalation left %d owner questions", tc.name, n)
		}
	}

	for _, tc := range []struct {
		name, label string
		args        doc
	}{
		{"grant", "needs your grant", doc{"kind": "authority", "text": "Grant the project the CI log read.",
			"lever": doc{"kind": "grant", "changes": "the github connection grant of project hello-world"}}},
		{"secret", "needs something only you hold", doc{"kind": "only-you", "text": "Install the vendor key.",
			"lever": doc{"kind": "secret", "changes": "the VENDOR_KEY secret"}}},
		{"product", "a product decision", doc{"kind": "product", "text": "Which baseline?"}},
	} {
		id := "invented-lever-ok-" + tc.name
		raise(id)
		tc.args["id"] = id
		reply, err := escalate(tc.args)
		if err != nil || reply.QuestionId == "" {
			t.Fatalf("%s: got %+v, %v, want a new owner question", tc.name, reply, err)
		}
		var text string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM question WHERE id=$1`, reply.QuestionId).Scan(&text); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, tc.label) {
			t.Errorf("%s: question %q lacks %q", tc.name, text, tc.label)
		}
		if lever, _ := tc.args["lever"].(doc); lever != nil && !strings.Contains(text, "An answer changes: "+lever["changes"].(string)) {
			t.Errorf("%s: question %q does not state what an answer changes", tc.name, text)
		}
	}
}
