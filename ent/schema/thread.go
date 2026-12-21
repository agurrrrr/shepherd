package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// Thread is one conversation inside a project. Every project task belongs to
// exactly one thread, and the provider session lives on the thread, not on the
// sheep that ran the task: the next task of the thread resumes it whichever
// sheep runs it. A thread runs one task at a time.
//
// kind is fixed at creation:
//   - default:  the project's fallback thread for tasks that name no thread
//     (one per project).
//   - issue:    the thread of one issue; every run of the issue joins it.
//   - schedule: the thread of one schedule.
//   - chat:     a thread the user opened ("new conversation").
//   - shepherd: the only thread without a project. It holds the session the
//     shepherd's (목자) commands resume; shepherd tasks are not linked to it.
type Thread struct {
	ent.Schema
}

// Fields of the Thread.
func (Thread) Fields() []ent.Field {
	return []ent.Field{
		field.String("title").
			Default("").
			Comment("대화 제목 (이슈 대화는 이슈 제목, 스케줄 대화는 스케줄 이름)"),
		field.Enum("kind").
			Values("default", "issue", "schedule", "chat", "shepherd").
			Immutable().
			Comment("대화 종류 (default=프로젝트 기본 대화, issue, schedule, chat=사용자가 연 대화, shepherd=목자 지시 대화)"),
		field.Enum("status").
			Values("open", "closed").
			Default("open").
			Comment("대화 상태"),
		field.String("session_id").
			Optional().
			Comment("이 대화가 이어 쓰는 프로바이더 세션 ID"),
		field.String("session_provider").
			Optional().
			Comment("session_id를 만든 프로바이더. 다른 프로바이더로 실행하면 새 세션으로 시작한다"),
		field.String("session_dir").
			Optional().
			Comment("session_id를 만든 실행 폴더. 실행 폴더가 바뀌면 새 세션으로 시작한다 (docs/parallel-worktrees.md A)"),
		field.Enum("merge_state").
			Values("none", "pending", "merged", "conflict").
			Default("none").
			Comment("프로젝트 폴더로의 병합 상태"),
		field.Text("merge_detail").
			Optional().
			Comment("병합 상세 (충돌 파일 목록 등)"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
		field.Time("closed_at").
			Optional().
			Nillable().
			Comment("닫은 시각"),
	}
}

// Indexes of the Thread. The partial unique indexes keep one default thread
// per project and one shepherd thread, so two concurrent get-or-create calls
// cannot both insert one.
func (Thread) Indexes() []ent.Index {
	return []ent.Index{
		index.Edges("project").StorageKey("thread_by_project"),
		index.Edges("project").
			Unique().
			Annotations(entsql.IndexWhere("kind = 'default'")).
			StorageKey("thread_default_per_project"),
		index.Fields("kind").
			Unique().
			Annotations(entsql.IndexWhere("kind = 'shepherd'")).
			StorageKey("thread_single_shepherd"),
	}
}

// Edges of the Thread.
func (Thread) Edges() []ent.Edge {
	return []ent.Edge{
		// Required for every kind but shepherd; the creating functions in
		// internal/queue always set it.
		edge.From("project", Project.Type).
			Ref("threads").
			Unique(),
		edge.From("issue", Issue.Type).
			Ref("thread").
			Unique(),
		edge.From("schedule", Schedule.Type).
			Ref("thread").
			Unique(),
		edge.To("tasks", Task.Type),
	}
}
