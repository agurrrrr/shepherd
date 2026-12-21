package mcp

// ListCoreToolDefs returns the list of core tool definitions (task_*, get_*, skill_load, issue_*).
// This is shared between handleToolsList() (MCP stdio) and the embedded provider.
// Issue tools are folded here so stdio / embedded / MAGI enumerations all pick them up.
func ListCoreToolDefs() []Tool {
	core := []Tool{
		{
			Name:        "task_start",
			Description: "작업을 큐에 추가합니다. 추가된 작업은 조건에 맞는 양이 쉬고 있으면 자동으로 실행됩니다. 같은 프로젝트의 작업은 한 번에 하나씩 실행됩니다. 작업은 대화(thread) 하나에 속하고, 같은 대화의 작업은 앞 작업의 세션을 이어 씁니다.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]Property{
					"sheep_name":   {Type: "string", Description: "양 이름 (지정하면 그 양만 실행. 생략하면 프로젝트·이슈의 프로바이더에 맞는 쉬는 양을 자동 배정)"},
					"project_name": {Type: "string", Description: "프로젝트 이름"},
					"prompt":       {Type: "string", Description: "작업 내용 (Claude에게 전달할 프롬프트)"},
					"thread_id":    {Type: "number", Description: "대화 ID (지정하면 그 대화에 넣어 그 대화의 세션을 이어 씀. 생략하면 프로젝트의 기본 대화)"},
				},
				Required: []string{"project_name", "prompt"},
			},
		},
		{
			Name:        "task_complete",
			Description: "지금 실행 중인 자기 작업의 완료를 기록합니다. task_id에는 시스템 프롬프트의 Current task id 값을 쓰십시오. 다른 작업이나 이미 끝난 작업의 task_id는 거부됩니다",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]Property{
					"task_id":        {Type: "number", Description: "작업 ID (숫자 또는 \"8201\" / \"#8201\" 문자열. id 키도 허용)"},
					"id":             {Type: "number", Description: "task_id 별칭"},
					"summary":        {Type: "string", Description: "작업 요약"},
					"files_modified": {Type: "string", Description: "수정된 파일 목록 (쉼표 구분)"},
				},
				Required: []string{"task_id", "summary"},
			},
		},
		{
			Name:        "task_error",
			Description: "지금 실행 중인 자기 작업의 에러를 기록합니다. task_id에는 시스템 프롬프트의 Current task id 값을 쓰십시오. 다른 작업이나 이미 끝난 작업의 task_id는 거부됩니다",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]Property{
					"task_id": {Type: "number", Description: "작업 ID (숫자 또는 숫자 문자열. id 키도 허용)"},
					"id":      {Type: "number", Description: "task_id 별칭"},
					"error":   {Type: "string", Description: "에러 메시지"},
				},
				Required: []string{"task_id", "error"},
			},
		},
		{
			Name:        "get_history",
			Description: "프로젝트의 끝난 작업(완료/실패/중단) 히스토리를 조회합니다. 진행 중(pending/running)인 작업은 포함되지 않습니다 — 지금 실행 중인 작업은 바로 당신 자신이므로, 진행 중 작업 확인이 필요하면 get_status를 쓰세요",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]Property{
					"project_name": {Type: "string", Description: "프로젝트 이름"},
					"limit":        {Type: "number", Description: "조회할 개수 (기본 10)"},
				},
				Required: []string{"project_name"},
			},
		},
		{
			Name:        "get_task_detail",
			Description: "작업 상세 정보(요청 프롬프트, 결과 요약, 에러, 수정 파일, 체크포인트 변경 통계, 비용, 타임스탬프, 출력 로그)를 전체 조회합니다. 변경 통계에는 파일별 추가/삭제와 작업 중 커밋이 포함되며, 전체 diff는 `shepherd task diff <id> --patch`로 확인합니다. get_history로 ID를 얻은 뒤 task_id로 호출하세요. 숫자·숫자 문자열·id 별칭을 받습니다.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]Property{
					"task_id": {Type: "number", Description: "작업 ID (숫자 또는 \"8201\" / \"#8201\" 문자열)"},
					"id":      {Type: "number", Description: "task_id 별칭. CLI `shepherd task detail <id>` 와 같은 키"},
				},
				Required: []string{"task_id"},
			},
		},
		{
			Name:        "get_status",
			Description: "전체 시스템 상태를 조회합니다",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]Property{},
			},
		},
		{
			Name:        "skill_load",
			Description: "Load full content of a skill by name. Use this when you need detailed instructions from a project skill.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]Property{
					"skill_name": {Type: "string", Description: "Name of the skill to load"},
				},
				Required: []string{"skill_name"},
			},
		},
	}
	return append(core, append(getIssueToolsList(), getShepherdToolsList()...)...)
}
