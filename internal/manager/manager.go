package manager

// The natural-language router that used to live here (Analyze / ClassifyIntent
// and their Claude/OpenCode CLI helpers) was removed with POST /api/command in
// issue #598. The shepherd (목자) itself now receives user instructions through
// POST /api/shepherd/tasks and decides what to do with the manager agent — a
// single LLM run with full MCP tools replaces the old one-shot intent
// classifier. See EnqueueShepherdTask in tasks.go.
