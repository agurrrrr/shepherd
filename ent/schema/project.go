package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"

	"github.com/agurrrrr/shepherd/internal/worktree"
)

// Project holds the schema definition for the Project entity.
type Project struct {
	ent.Schema
}

// Fields of the Project.
func (Project) Fields() []ent.Field {
	return []ent.Field{
		field.String("name").
			Unique().
			NotEmpty().
			Comment("프로젝트 이름"),
		field.String("path").
			NotEmpty().
			Comment("프로젝트 경로"),
		field.String("description").
			Optional().
			Comment("프로젝트 설명"),
		field.String("repo_url").
			Optional().
			Comment("git origin에서 추출한 저장소 HTTPS URL (거의 변하지 않으므로 캐시)"),
		field.JSON("mcp_servers", map[string]interface{}{}).
			Optional().
			Comment("프로젝트별 MCP 서버 활성화 설정: {server_name: {enabled: bool}}"),
		field.String("default_provider").
			Optional().
			Comment("이 프로젝트 작업의 기본 프로바이더. 비어 있으면 전역 설정 default_provider"),
		field.String("default_model").
			Optional().
			Comment("이 프로젝트 작업의 기본 모델. 비어 있으면 프로바이더의 전역 기본 모델"),
		field.Bool("hidden").
			Default(false).
			Comment("숨김 처리 여부 — 사이드바 목록에서 제외된다 (프로젝트 자체는 그대로 동작)"),
		field.Int("parallelism").
			Default(1).
			Min(1).
			Comment("프로젝트 병렬 작업 수. 1=모든 작업을 프로젝트 폴더에서 직렬 실행, 2 이상=모든 작업을 대화별 git worktree에서 실행하고 성공하면 프로젝트 폴더로 자동 병합"),
		field.JSON("worktree_setup", []worktree.SetupStep{}).
			Optional().
			Comment("대화 worktree 준비 단계 목록 (copy/link/run). 기본값은 빈 목록"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Edges of the Project.
func (Project) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("tasks", Task.Type),
		edge.To("schedules", Schedule.Type),
		edge.To("skills", Skill.Type),
		edge.To("wiki_pages", WikiPage.Type),
		edge.To("wiki_versions", WikiPageVersion.Type),
		edge.To("issues", Issue.Type),
		edge.To("threads", Thread.Type),
	}
}
