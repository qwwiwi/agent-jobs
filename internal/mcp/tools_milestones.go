package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// MilestoneGetInput is milestone_get's input.
type MilestoneGetInput struct {
	ID int64 `json:"id" jsonschema:"milestone id from milestone_create or milestone_list"`
}

func addMilestoneCreate(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name:        "milestone_create",
		InputSchema: milestoneSchemas["milestone_create"].schema,
		Description: "Create a milestone (a stage of work) with its tasks in one call and return its tree. Only title and tasks " +
			"are required; each task has a key (T1, T2, ...), a title, optional depends_on (keys, each with a one-line reason in depends_why: set an edge only where the tasks edit the same files or modules, share a money path, or one consumes the other's output; an edge without a reason is dropped and listed in depends_dropped), covers (requirement IDs) and " +
			"skills (job_start's skills edits, planned once here: a job_start on the task without skills gets them). " +
			"A task may also store its own plan, checked by job_start's rules: brief, kind, model or complexity, paths, its own repo " +
			"(so one milestone spans several repositories; empty = the milestone's) and base (empty = the milestone's branch); " +
			"job_start(milestone, task) then needs nothing else, and an argument it gives wins over the stored one. " +
			"With auto_start true (default false) the daemon itself starts every ready task that stores a brief, once, as the " +
			"outcomes of its dependencies are accepted; a task without a brief stays manual. " +
			"Otherwise run its tasks with job_start(milestone, task):a task waits (blocked) until every task it depends on is done " +
			"(its job's outcome accepted), independent tasks run in parallel, up to the daemon's max_running (leave max_parallel unset; it caps the milestone, 1 = one after another). " +
			"A job on a task with depends_on gets a \"Prior results\" section with those tasks' accepted jobs.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in jobs.MilestoneCreate) (*sdk.CallToolResult, jobs.MilestoneView, error) {
		v, err := d.Manager.CreateMilestone(ctx, in)
		if err != nil {
			return nil, jobs.MilestoneView{}, err
		}
		if in.AutoStart {
			// The jobs the daemon starts on it are this session's: their lines wake it.
			d.Manager.RecordMilestoneOriginFromEnv(v.ID)
		}
		return nil, *v, nil
	})
}

func addMilestoneSet(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name:        "milestone_set",
		InputSchema: milestoneSchemas["milestone_set"].schema,
		Description: "Edit a milestone in place and return its tree: title, goal, branch, order, max_parallel, status " +
			"(open | done | dropped), close_note, auto_start (the daemon starts the ready tasks that store a brief; false stops that); tasks to add or edit by key (a task's own plan too: brief, kind, " +
			"model, complexity, repo, base, paths; a field left out keeps its value, an empty one clears it; each is checked by " +
			"job_start's rules); keys to drop. Nothing is deleted. Closing as done " +
			"is refused while a task is not done or dropped. Task status is derived from its jobs, never set here.",
	}, func(ctx context.Context, req *sdk.CallToolRequest, in jobs.MilestoneSet) (*sdk.CallToolResult, jobs.MilestoneView, error) {
		// The SDK validated and decoded the id as a float64; the raw arguments keep its exact text.
		if err := exactMilestoneID(req.Params.Arguments, in.ID); err != nil {
			return nil, jobs.MilestoneView{}, err
		}
		v, err := d.Manager.SetMilestone(ctx, in)
		if err != nil {
			return nil, jobs.MilestoneView{}, err
		}
		if in.AutoStart != nil && *in.AutoStart {
			d.Manager.RecordMilestoneOriginFromEnv(v.ID)
		}
		return nil, *v, nil
	})
}

func addMilestoneGet(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name: "milestone_get",
		Description: "The full tree of one milestone: its fields; each task with its derived status (dropped, blocked, running, " +
			"review, done, failed, ready), depends_on, covers, planned skills and jobs (each with the skills it got); ready (the keys a job can start on now); progress " +
			"(tasks done of total, dropped left out; acceptance met of total covered, from the latest judge verdict, null without " +
			"one); uncovered (live checklist rows no task covers, when tied to a checklist). A task that stores its own plan shows it " +
			"(brief, kind, model, complexity, repo, base, paths); auto_start says whether the daemon starts the ready tasks itself, auto_start_held why it starts none now " +
			"(the config switch is off, or the owner's gate command said no at the last tick), and a task's auto_start_error why its " +
			"automatic start was refused (change the task's plan, or start it with job_start); phases are the rows of a status block, " +
			"one per task that is not dropped: key, label (the key and the start of the title, at most 12 characters), percent " +
			"(0 ready, blocked or failed; 50 running; 80 review; 100 done) and state (the task's status).",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in MilestoneGetInput) (*sdk.CallToolResult, jobs.MilestoneView, error) {
		v, err := d.Manager.MilestoneTree(ctx, in.ID)
		if err != nil {
			return nil, jobs.MilestoneView{}, err
		}
		return nil, *v, nil
	})
}

func addMilestoneList(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name: "milestone_list",
		Description: "List milestones ordered by repo, then order, then creation; filters: status, repo, checklist_id, " +
			"updated_since (the change cursor: updated_at moves on any change to the milestone, its tasks or their jobs). " +
			"tree=true returns each with its full tree (as milestone_get): with repo, the whole project in one call.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in jobs.MilestoneListRequest) (*sdk.CallToolResult, jobs.MilestonesView, error) {
		v, err := d.Manager.ListMilestones(ctx, in)
		if err != nil {
			return nil, jobs.MilestonesView{}, err
		}
		return nil, *v, nil
	})
}
