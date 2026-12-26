<script>
	import { page } from '$app/stores';
	import { goto } from '$app/navigation';
	import { onMount, onDestroy, untrack } from 'svelte';
	import { apiGet, apiPost, apiPatch, apiPut, apiDelete } from '$lib/api.js';
	import { onSSE } from '$lib/sse.js';
	import {
		newThreadBuffers,
		threadEntry,
		appendThreadOutput,
		startThreadTask,
		finishThreadTask,
		setThreadLines,
		markThreadRead
	} from '$lib/threadBuffers.js';
	import { thinkingByProject } from '$lib/stores.js';
	import { t } from '$lib/i18n/index.js';
	import { formatDateTime } from '$lib/shepherdFormat.js';
	import StatusBadge from '$lib/components/StatusBadge.svelte';
	import ThreadTabs from '$lib/components/ThreadTabs.svelte';
	import ThreadPane from '$lib/components/ThreadPane.svelte';
	import MergeStatusPanel from '$lib/components/MergeStatusPanel.svelte';
	import CommandInput from '$lib/components/CommandInput.svelte';
	import Pagination from '$lib/components/Pagination.svelte';
	import GitGraph from '$lib/components/GitGraph.svelte';
	import ScheduleForm from '$lib/components/ScheduleForm.svelte';
	import SkillForm from '$lib/components/SkillForm.svelte';
	import FileBrowser from '$lib/components/FileBrowser.svelte';
	import IssueTab from '$lib/components/IssueTab.svelte';
	import ProjectSettings from '$lib/components/ProjectSettings.svelte';
	import MarkdownBody from '$lib/components/MarkdownBody.svelte';
	import PageTabs from '$lib/components/PageTabs.svelte';
	import Icon from '$lib/components/Icon.svelte';

	let projectName = $state('');
	let project = $state(null);
	let loading = $state(true);
	let activeTab = $state('output');

	const PROJECT_TABS = [
		{ id: 'output', label: 'Live Output', icon: 'terminal' },
		{ id: 'history', label: 'Task History', icon: 'clock' },
		{ id: 'files', label: 'Files', icon: 'folder' },
		{ id: 'git', label: 'Git', icon: 'git-branch' },
		{ id: 'schedules', label: 'Schedules', icon: 'alarm-clock' },
		{ id: 'skills', label: 'Skills', icon: 'book-open' },
		{ id: 'issues', label: 'Issues', icon: 'list-checks' },
		{ id: 'wiki', label: 'Wiki', icon: 'file-text' },
		{ id: 'settings', label: 'Settings', icon: 'settings' }
	];

	// Conversations (#21): one tab, one output buffer, one running task per
	// thread. The tab row (#50) opens with the default conversation and the
	// ones working now (a running or pending task, a merge waiting for the
	// user). A conversation that starts working joins it and stays until it
	// closes or the screen reloads. `threads` is that list, from
	// GET /api/projects/:name/threads?view=active&include=<ids to keep>; every
	// other conversation is reached through the conversation list. `buffers`
	// holds the per-thread live output managed by threadBuffers.js
	// (re-assigned after mutations because it is $state.raw).
	let threads = $state([]);
	let buffers = $state.raw(newThreadBuffers());
	let activeThreadId = $state(null);
	// Conversations the user opened on this screen: the ?thread= link, picks
	// from the conversation list, new conversations and every selected tab.
	// Their tabs stay even when the conversation is closed.
	let openedThreadIds = new Set();
	// Idle tabs kept across list refreshes; the oldest go first.
	const MAX_KEPT_TABS = 50;
	// Every conversation of the project, for the Task History filter and
	// thread column. Loaded while that tab is open.
	let historyThreads = $state([]);

	let activeThread = $derived(threads.find((t) => t.id === activeThreadId) || null);
	// Header pill and Stop/Inject buttons follow the active conversation (#11:
	// assignment is per task, so this is whoever picked up its running task).
	let runningSheepName = $derived(activeThread?.running_sheep || '');
	let runningTaskId = $derived(activeThread?.running_task_id || null);
	let hasRunningTask = $derived(!!activeThread?.running_task_id);
	// #51: a conversation whose task is queued shows that it waits and why
	// (the dispatcher's reason from the thread list), not an empty pane.
	let waitingThread = $derived(activeThread && !activeThread.running_task_id && activeThread.pending_count > 0 ? activeThread : null);
	let waitingTasks = $state([]);
	$effect(() => {
		const id = waitingThread?.id;
		const count = waitingThread?.pending_count;
		if (!id) {
			waitingTasks = [];
			return;
		}
		untrack(() => loadWaitingTasks(id, count));
	});
	// The Live Output tab dot: any conversation of the project is working.
	let anyRunningTask = $derived(threads.some((t) => t.running_task_id));

	let threadTabs = $derived(threads
		.map((t) => ({ ...t, unread: threadEntry(buffers, t.id)?.unread || 0 })));
	let activeLines = $derived(threadEntry(buffers, activeThreadId)?.lines || []);

	// Merge status card (#22): opened by clicking a tab's merge badge. It
	// follows the selected thread — switching tabs closes it, and the
	// thread_updated refresh keeps its state fresh after a merge action.
	let mergePanelId = $state(null);
	let mergePanelThread = $derived(threads.find((t) => t.id === mergePanelId && t.id === activeThreadId
		&& t.status === 'open' && t.merge_state && t.merge_state !== 'none') || null);
	let runningCount = $derived(threads.filter((t) => t.running_task_id).length);

	// Sheep pool (#11): the pool decides which sheep can pick up a task, so
	// the page watches it for the "no sheep for this provider" banner.
	let sheepList = $state([]);
	// Tab list for the shared PageTabs bar (#621). The Live Output tab carries
	// the pulsing dot while any conversation has a running task.
	let pageTabs = $derived(PROJECT_TABS.map((tab) => ({ ...tab, live: tab.id === 'output' && anyRunningTask })));
	// Global OpenCode "thinking" default; per-project override lives in
	// $thinkingByProject and wins when the user has explicitly toggled.
	let opencodeThinkingDefault = $state(false);
	let thinkingChecked = $derived.by(() => {
		const overrides = $thinkingByProject || {};
		if (projectName && Object.prototype.hasOwnProperty.call(overrides, projectName)) {
			return !!overrides[projectName];
		}
		return opencodeThinkingDefault;
	});

	function toggleThinking(e) {
		const checked = e.target.checked;
		thinkingByProject.update((m) => ({ ...(m || {}), [projectName]: checked }));
	}

	// Model option lists per provider (#11). The header's provider select now
	// edits the project's defaults (PATCH /api/projects/:name), so the model
	// selector lists the options of the *effective* provider: the project
	// default, or the global default when the project follows it.
	let opencodeModelOptions = $state([]);
	let piModelOptions = $state([]);
	let grokModelOptions = $state([]);
	let codexModelOptions = $state([]);
	let antigravityModelOptions = $state([]);
	let embeddedModelOptions = $state([]);
	let globalDefaultProvider = $state('claude');

	// The provider a task of this project resolves to when nothing more
	// specific is set: project default → global default. "auto" folds into
	// claude for display purposes, mirroring the processor.
	let effectiveProvider = $derived.by(() => {
		const p = project?.default_provider || globalDefaultProvider || 'claude';
		return p === 'auto' ? 'claude' : p;
	});

	// Providers that take an explicit model selector. Claude uses a fixed CLI
	// model, so it has no per-project selector here. Embedded gets a model
	// selector (the configured endpoints) but no Thinking toggle — its thinking
	// is configured per endpoint in Settings.
	let providerHasModel = $derived(
		effectiveProvider === 'opencode' ||
		effectiveProvider === 'pi' || effectiveProvider === 'grok' ||
		effectiveProvider === 'codex' || effectiveProvider === 'antigravity' || effectiveProvider === 'embedded'
	);
	// Thinking toggle applies only to the CLI-harness providers, not embedded.
	let providerHasThinking = $derived(
		effectiveProvider === 'opencode' || effectiveProvider === 'pi'
	);

	// Provider 사용유무 (설정에서 끄면 선택지에서 숨김). 기본 모두 켜짐.
	// auto는 설정 토글 대상이 아니라(provider_enabled_auto 없음) 항상 보인다.
	let providerEnabled = $state({ claude: true, opencode: true, pi: true, grok: true, codex: true, antigravity: true, embedded: true, magi: true });
	const PROVIDER_OPTIONS = [
		{ value: 'claude', label: 'Claude' },
		{ value: 'opencode', label: 'OpenCode' },
		{ value: 'pi', label: 'Pi' },
		{ value: 'grok', label: 'Grok' },
		{ value: 'codex', label: 'Codex' },
		{ value: 'antigravity', label: 'Antigravity' },
		{ value: 'embedded', label: 'Embedded' },
		{ value: 'magi', label: 'MAGI 🧠' },
		{ value: 'auto', label: 'Auto' }
	];
	// Model option list for the effective provider.
	let activeModelOptions = $derived(
		effectiveProvider === 'pi' ? piModelOptions :
		effectiveProvider === 'grok' ? grokModelOptions :
		effectiveProvider === 'codex' ? codexModelOptions :
		effectiveProvider === 'antigravity' ? antigravityModelOptions :
		effectiveProvider === 'embedded' ? embeddedModelOptions :
		opencodeModelOptions
	);

	// A sheep can run the effective provider when its provider matches
	// ("auto" sheep fold into claude, like the processor does). The banner
	// above the input bar warns when the pool has none.
	let hasSheepForProvider = $derived(
		sheepList.some((s) => s.provider === effectiveProvider || (effectiveProvider === 'claude' && s.provider === 'auto'))
	);

	// The server keeps the model with the provider it was picked for, so one
	// change can move both fields; the answer carries the stored pair.
	async function saveDefaults(change) {
		const res = await apiPatch(`/api/projects/${encodeURIComponent(projectName)}`, change);
		if (res?.success && res.data) {
			project = { ...project, default_provider: res.data.default_provider, default_model: res.data.default_model };
		}
		return !!res?.success;
	}

	async function changeDefaultProvider(e) {
		if (await saveDefaults({ default_provider: e.target.value })) await loadSheepPool();
	}

	async function changeDefaultModel(e) {
		await saveDefaults({ default_model: e.target.value });
	}

	async function loadSheepPool() {
		const res = await apiGet('/api/sheep');
		if (res?.data) sheepList = res.data;
	}

	// One-time migration (#11): the per-project model choice used to live in
	// the browser (shepherd_model_by_project). Move it to the server's project
	// default model when that field is still empty, then drop the local copy.
	// The browser never stored which provider the model was picked for, so it
	// moves only when the project's provider offers that model.
	function migrateBrowserModelChoice() {
		let stored = null;
		try {
			const raw = JSON.parse(localStorage.getItem('shepherd_model_by_project') || '{}');
			stored = raw?.[projectName] || null;
			if (stored) {
				delete raw[projectName];
				localStorage.setItem('shepherd_model_by_project', JSON.stringify(raw));
			}
		} catch {
			return;
		}
		if (stored && project && !project.default_model && providerHasModel && activeModelOptions.some((o) => o.id === stored)) {
			saveDefaults({ default_model: stored });
		}
	}

	// Task history
	let tasks = $state([]);
	let taskPage = $state(1);
	let taskTotal = $state(0);
	let taskTotalPages = $state(1);
	let taskLimit = 10;
	let tasksLoaded = $state(false);
	let taskSearchQuery = $state('');
	// #21: filter the history to one conversation.
	let threadFilter = $state('');

	// Documents
	let docs = $state([]);
	// Git
	let gitLoaded = $state(false);

	// Schedules
	let projectSchedules = $state([]);
	let schedulesLoaded = $state(false);
	let showScheduleForm = $state(false);
	let editingSchedule = $state(null);

	// Skills
	let projectSkills = $state([]);
	let skillsLoaded = $state(false);
	let showSkillForm = $state(false);
	let editingSkillItem = $state(null);

	// Files tab key — changes to force FileBrowser remount on project switch
	let filesKey = $state(0);

	// Wiki
	let wikiPages = $state([]);
	let wikiLoaded = $state(false);
	let wikiSelectedPage = $state(null);
	let wikiEditing = $state(false);
	let wikiEditContent = $state('');
	let wikiEditTitle = $state('');
	let wikiNavCollapsed = $state(false);
	const WIKI_NAV_KEY = 'shepherd_wiki_nav_collapsed';

	let unsubs = [];

	const VALID_TABS = ['output', 'history', 'files', 'git', 'schedules', 'skills', 'issues', 'wiki', 'settings'];

	// React to route param changes
	$effect(() => {
		const newName = decodeURIComponent($page.params.name);
		if (newName !== projectName) {
			projectName = newName;
			if (typeof window !== 'undefined') {
				const requestedTab = $page.url.searchParams.get('tab');
				const requestedThread = Number($page.url.searchParams.get('thread')) || null;
				resetAndLoad(requestedTab, requestedThread);
			}
		}
	});

	function resetAndLoad(initialTab = null, initialThread = null) {
		project = null;
		loading = true;
		threads = [];
		buffers = newThreadBuffers();
		activeThreadId = initialThread;
		openedThreadIds = new Set(initialThread ? [initialThread] : []);
		historyThreads = [];
		sheepList = [];
		tasks = [];
		tasksLoaded = false;
		taskPage = 1;
		threadFilter = '';
		filesKey++; // force FileBrowser remount
		gitLoaded = false;
		projectSchedules = [];
		schedulesLoaded = false;
		showScheduleForm = false;
		editingSchedule = null;
		projectSkills = [];
		skillsLoaded = false;
		showSkillForm = false;
		editingSkillItem = null;
		wikiPages = [];
		wikiLoaded = false;
		wikiSelectedPage = null;
		wikiEditing = false;
		wikiEditContent = '';
		wikiEditTitle = '';
		activeTab = 'output';
		loadProject();
		if (initialTab && initialTab !== 'output' && VALID_TABS.includes(initialTab)) {
			switchTab(initialTab);
		}
	}

	onMount(() => {
		try {
			wikiNavCollapsed = localStorage.getItem(WIKI_NAV_KEY) === '1';
		} catch {
			/* ignore */
		}

		// SSE: live output, one buffer per conversation (#21). Events carry
		// thread_id (#17); lines without it (shepherd tasks) are not project
		// output and are skipped.
		unsubs.push(onSSE('output', (data) => {
			if (data.project_name !== projectName) return;
			if (appendThreadOutput(buffers, data.thread_id, data.text, data.thread_id === activeThreadId)) {
				buffers = { ...buffers };
			}
		}));

		// SSE: sheep renamed (#638) — the header pill keys on the running
		// sheep's name, so patch the threads when the renamed one runs them.
		unsubs.push(onSSE('sheep_renamed', (data) => {
			if (!data?.new_name) return;
			threads = threads.map((t) =>
				data.new_name === t.running_sheep || data.old_name === t.running_sheep
					? { ...t, running_sheep: data.new_name }
					: t
			);
		}));

		// SSE reconnect: events broadcast while disconnected are lost, so refetch
		// the thread list and refill every running conversation's output
		// (otherwise a finished task can leave the UI stuck on "working").
		unsubs.push(onSSE('reconnect', () => loadThreads({ refillRunning: true })));

		// Mobile browsers suspend EventSource when backgrounded and may not fire
		// onerror, so the reconnect event can be missed too. Re-sync whenever the
		// tab becomes visible again as a safety net.
		if (typeof document !== 'undefined') {
			const onVisible = () => { if (document.visibilityState === 'visible') loadThreads(); };
			document.addEventListener('visibilitychange', onVisible);
			unsubs.push(() => document.removeEventListener('visibilitychange', onVisible));
		}

		// SSE: task events -> per-thread buffers and history refresh. The thread
		// list is the authority on who runs what, so refetch it on every change.
		unsubs.push(onSSE('task_complete', (data) => {
			if (data.project_name !== projectName) return;
			if (finishThreadTask(buffers, data)) buffers = { ...buffers };
			loadThreads();
			if (tasksLoaded) loadTasks();
		}));
		unsubs.push(onSSE('task_fail', (data) => {
			if (data.project_name !== projectName) return;
			if (finishThreadTask(buffers, data)) buffers = { ...buffers };
			loadThreads();
			if (tasksLoaded) loadTasks();
		}));
		unsubs.push(onSSE('task_stop', (data) => {
			if (data.project_name !== projectName) return;
			if (finishThreadTask(buffers, data)) buffers = { ...buffers };
			loadThreads();
			if (tasksLoaded) loadTasks();
		}));
		unsubs.push(onSSE('task_start', (data) => {
			if (data.project_name !== projectName) return;
			// Restart only this conversation's buffer with the prompt line.
			if (startThreadTask(buffers, data)) buffers = { ...buffers };
			loadThreads();
			if (tasksLoaded) loadTasks();
		}));

		// SSE: conversation created or changed — including from other browser
		// windows. The list refetch keeps tabs, titles and merge badges fresh.
		const onThreadEvent = (data) => {
			if (data.project_name !== projectName) return;
			loadThreads();
			if (activeTab === 'history') loadHistoryThreads();
		};
		unsubs.push(onSSE('thread_created', onThreadEvent));
		unsubs.push(onSSE('thread_updated', onThreadEvent));
	});

	onDestroy(() => unsubs.forEach(fn => fn()));

	// Loading ends when the project and the tab row are known. Reading the
	// conversations' output continues after that (#50).
	async function loadProject() {
		refillRunningPending = true;
		const [res, configRes, modelRes, sheepRes, threadsListed] = await Promise.all([
			apiGet(`/api/projects/${encodeURIComponent(projectName)}`),
			apiGet('/api/config'),
			apiGet('/api/config/model-options'),
			apiGet('/api/sheep'),
			loadThreadList()
		]);
		if (configRes?.data) {
			opencodeThinkingDefault = !!configRes.data.opencode_thinking_default;
			globalDefaultProvider = configRes.data.default_provider || 'claude';
			providerEnabled = {
				claude: configRes.data.provider_enabled_claude !== false,
				opencode: configRes.data.provider_enabled_opencode !== false,
				pi: configRes.data.provider_enabled_pi !== false,
				grok: configRes.data.provider_enabled_grok !== false,
				codex: configRes.data.provider_enabled_codex !== false,
				antigravity: configRes.data.provider_enabled_antigravity !== false,
				embedded: configRes.data.provider_enabled_embedded !== false,
				magi: configRes.data.provider_enabled_magi !== false
			};
		}
		if (modelRes?.data) {
			opencodeModelOptions = modelRes.data.opencode || [];
			piModelOptions = modelRes.data.pi || [];
			grokModelOptions = modelRes.data.grok || [];
			codexModelOptions = modelRes.data.codex || [];
			antigravityModelOptions = modelRes.data.antigravity || [];
			embeddedModelOptions = modelRes.data.embedded || [];
		}
		if (sheepRes?.data) sheepList = sheepRes.data;
		if (res?.data) {
			project = res.data;
			migrateBrowserModelChoice();
		}
		loading = false;
		if (threadsListed) loadThreadOutputs();
	}

	// The thread list is the authority on each conversation's running task and
	// sheep, its pending count and merge state. Also the resync after a
	// missed-events window (SSE reconnect or tab refocus). With
	// `refillRunning`, every conversation with a running task gets its output
	// re-read from GET /api/tasks/:id so a reload or reconnect refills the
	// live buffer.
	async function loadThreads({ refillRunning = false } = {}) {
		refillRunningPending ||= refillRunning;
		if (await loadThreadList()) await loadThreadOutputs();
	}

	// Requests overlap (SSE bursts, a pick from the list during a refresh), and
	// only the newest one carries the current opened ids, so an older answer
	// is dropped. A refill it was asked for stays pending for the newest.
	let threadListSeq = 0;
	let refillRunningPending = false;

	// Resolves to true when this call's answer became the tab row.
	async function loadThreadList() {
		if (!projectName) return false;
		const seq = ++threadListSeq;
		const shown = threads.map((t) => t.id).filter((id) => !openedThreadIds.has(id));
		const include = [...shown, ...openedThreadIds].slice(-MAX_KEPT_TABS);
		const res = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/threads?view=active&include=${include.join(',')}`);
		if (seq !== threadListSeq || !res?.data) return false;
		threads = res.data.filter((t) => t.status === 'open' || openedThreadIds.has(t.id)
			|| t.merge_state === 'pending' || t.merge_state === 'conflict');
		openedThreadIds = new Set([...openedThreadIds].filter((id) => threads.some((t) => t.id === id)));
		if (!threads.some((t) => t.id === activeThreadId)) {
			const fallback = threads.find((t) => t.kind === 'default') || threads[0];
			activeThreadId = fallback ? fallback.id : null;
		}
		markThreadRead(buffers, activeThreadId);
		buffers = { ...buffers };
		syncUrl();
		return true;
	}

	async function loadThreadOutputs() {
		const refillRunning = refillRunningPending;
		refillRunningPending = false;
		if (refillRunning) {
			for (const t of threads) {
				if (t.running_task_id) await refillThreadOutput(t.id, t.running_task_id);
			}
		}
		await ensureThreadOutput(activeThreadId);
	}

	async function loadHistoryThreads() {
		const res = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/threads`);
		if (res?.data) historyThreads = res.data;
	}

	// Fill a conversation's buffer when it has none: the running task's stored
	// output, else the last task of that conversation.
	async function ensureThreadOutput(threadId) {
		if (!threadId) return;
		const entry = threadEntry(buffers, threadId);
		if (entry && entry.lines.length > 0) return;
		const t = threads.find((x) => x.id === threadId);
		if (t?.running_task_id) {
			await refillThreadOutput(threadId, t.running_task_id);
			return;
		}
		// created_at DESC would pick a later pending item and hide the running
		// live buffer, so the running task is preferred when there is one.
		const res = await apiGet(`/api/tasks?project=${encodeURIComponent(projectName)}&thread=${threadId}&limit=1`);
		const id = res?.data?.[0]?.id;
		if (!id) return;
		const taskRes = await apiGet(`/api/tasks/${id}`);
		if (taskRes?.data?.output?.length) {
			setThreadLines(buffers, threadId, taskRes.data.output);
			buffers = { ...buffers };
		}
	}

	async function refillThreadOutput(threadId, taskId) {
		const taskRes = await apiGet(`/api/tasks/${taskId}`);
		if (taskRes?.data?.output?.length) {
			setThreadLines(buffers, threadId, taskRes.data.output);
			buffers = { ...buffers };
		}
	}

	async function loadTasks() {
		const params = new URLSearchParams();
		params.set('project', projectName);
		params.set('page', taskPage);
		params.set('limit', taskLimit);
		if (taskSearchQuery.trim()) params.set('q', taskSearchQuery.trim());
		if (threadFilter) params.set('thread', String(threadFilter));
		const res = await apiGet(`/api/tasks?${params}`);
		if (res) {
			tasks = res.data || [];
			taskTotal = res.total || 0;
			taskTotalPages = res.total_pages || 1;
		}
		tasksLoaded = true;
	}

	let retryingId = $state(null);
	let retryFromId = $state(null);
	let cancellingId = $state(null);
	let deletingId = $state(null);

	async function retryTask(e, taskId) {
		e.preventDefault();
		e.stopPropagation();
		if (retryingId) return;
		retryingId = taskId;
		const res = await apiPost(`/api/tasks/${taskId}/retry`);
		retryingId = null;
		if (res?.success) {
			loadTasks();
		}
	}

	async function retryFromTask(e, taskId) {
		e.preventDefault();
		e.stopPropagation();
		if (retryFromId) return;
		retryFromId = taskId;
		const res = await apiPost(`/api/tasks/${taskId}/retry-from`);
		retryFromId = null;
		if (res?.success) {
			loadTasks();
		}
	}

	async function cancelPendingTask(e, taskId) {
		e.preventDefault();
		e.stopPropagation();
		if (cancellingId) return;
		if (!confirm(`Cancel pending task #${taskId}?`)) return;
		cancellingId = taskId;
		try {
			const res = await apiPost(`/api/tasks/${taskId}/cancel`, {});
			if (res?.success) {
				loadTasks();
			} else {
				alert(res?.message || 'Failed to cancel task');
			}
		} catch (err) {
			alert(err?.message || 'Failed to cancel task');
		} finally {
			cancellingId = null;
		}
	}

	async function deleteTask(e, taskId) {
		e.preventDefault();
		e.stopPropagation();
		if (deletingId) return;
		if (!confirm(`Delete task #${taskId}?`)) return;
		deletingId = taskId;
		try {
			const res = await apiDelete(`/api/tasks/${taskId}`);
			if (res?.success) {
				loadTasks();
			} else {
				alert(res?.message || 'Failed to delete task');
			}
		} catch (err) {
			alert(err?.message || 'Failed to delete task');
		} finally {
			deletingId = null;
		}
	}

	function switchTab(tab) {
		activeTab = tab;
		if (tab === 'history') {
			if (!tasksLoaded) loadTasks();
			loadHistoryThreads();
		}
		// Files tab: FileBrowser component manages its own state
		if (tab === 'git' && !gitLoaded) {
			gitLoaded = true;
		}
		if (tab === 'schedules' && !schedulesLoaded) {
			loadSchedules();
		}
		if (tab === 'skills' && !skillsLoaded) {
			loadProjectSkills();
		}
		if (tab === 'wiki' && !wikiLoaded) {
			loadWikiPages();
		}
		syncUrl();
	}

	// Keep the active section tab and conversation in the URL (#622 pattern:
	// copy the current query and touch only our keys), so a refresh or a shared
	// link opens the same view.
	function syncUrl() {
		if (typeof window === 'undefined' || !projectName) return;
		const qs = new URLSearchParams($page.url.searchParams);
		if (activeTab === 'output') qs.delete('tab');
		else qs.set('tab', activeTab);
		if (activeThreadId) qs.set('thread', String(activeThreadId));
		else qs.delete('thread');
		const query = qs.toString();
		goto(query ? `${$page.url.pathname}?${query}` : $page.url.pathname, {
			replaceState: true,
			noScroll: true,
			keepFocus: true
		});
	}

	// Follow URL changes made elsewhere (the Issues tab's conversation link):
	// a query-only navigation on this route does not re-trigger the param
	// effect above. Only the URL is a dependency — the current view is read
	// untracked, so switching tabs or conversations does not re-run this with
	// the pre-navigation URL and bounce the selection back.
	$effect(() => {
		if (typeof window === 'undefined') return;
		const search = $page.url.search;
		untrack(() => {
			const params = new URLSearchParams(search);
			const tab = params.get('tab') || 'output';
			if (VALID_TABS.includes(tab) && tab !== activeTab) switchTab(tab);
			const thread = Number(params.get('thread')) || null;
			if (thread && thread !== activeThreadId) openThread(thread);
		});
	});

	// Conversation actions (#21). The mutators return an error string or null;
	// ThreadTabs shows it under the tab row.
	async function selectThread(id) {
		if (activeThreadId === id) return;
		openedThreadIds.add(id);
		activeThreadId = id;
		markThreadRead(buffers, id);
		buffers = { ...buffers };
		syncUrl();
		await ensureThreadOutput(id);
	}

	// Show a conversation as a tab and switch to it, whether or not it is in
	// the tab row yet: a pick from the conversation list, a ?thread= link, a
	// new conversation. An id the project does not have falls back to the
	// default conversation when the list answers.
	async function openThread(id) {
		if (threads.some((t) => t.id === id)) return selectThread(id);
		openedThreadIds.add(id);
		activeThreadId = id;
		await loadThreads();
	}

	// One page of the project's conversations, most recently active first.
	async function loadThreadPage({ q, page }) {
		const params = new URLSearchParams({ limit: '30', page: String(page) });
		if (q) params.set('q', q);
		const res = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/threads?${params}`);
		return { items: res?.data || [], total: res?.total || 0, totalPages: res?.total_pages || 1 };
	}

	async function loadWaitingTasks(threadId, count) {
		const res = await apiGet(`/api/tasks?project=${encodeURIComponent(projectName)}&thread=${threadId}&status=pending&sort=asc&limit=${Math.min(count, 5)}`);
		if (waitingThread?.id === threadId) waitingTasks = res?.data || [];
	}

	async function createThread() {
		const res = await apiPost(`/api/projects/${encodeURIComponent(projectName)}/threads`, {});
		if (!res?.success || !res.data) return res?.message || 'Failed to create conversation';
		await openThread(res.data.id);
		return null;
	}

	async function renameThread(id, title) {
		const res = await apiPatch(`/api/threads/${id}`, { title });
		if (!res?.success) return res?.message || 'Failed to rename conversation';
		await loadThreads();
		return null;
	}

	// Closes the conversation and takes its tab away. A conversation that is
	// already closed only loses its tab.
	async function closeThread(id) {
		if (threads.find((t) => t.id === id)?.status !== 'closed') {
			const res = await apiPatch(`/api/threads/${id}`, { status: 'closed' });
			if (!res?.success) return res?.message || 'Failed to close conversation';
		}
		openedThreadIds.delete(id);
		await loadThreads();
		return null;
	}

	async function reopenThread(id) {
		const res = await apiPatch(`/api/threads/${id}`, { status: 'open' });
		if (!res?.success) return res?.message || 'Failed to reopen conversation';
		await loadThreads();
		return null;
	}

	// Merge actions (#22). The panel calls these with an action kind; each
	// returns an error string or null. The server's thread_updated events also
	// refresh the list, but the reload here keeps the badge fresh even when the
	// action leaves the state unchanged (e.g. a merge attempt that conflicts
	// again).
	async function runThreadMergeAction(id, kind) {
		const urls = {
			resolve: `/api/threads/${id}/resolve`,
			merge: `/api/threads/${id}/merge`,
			discard: `/api/threads/${id}/discard`
		};
		const body = kind === 'discard' ? { confirm: true } : {};
		const res = await apiPost(urls[kind], body);
		if (!res?.success) return res?.message || 'Merge action failed';
		await loadThreads();
		return null;
	}

	function openMergePanel(th) {
		mergePanelId = th.id;
		selectThread(th.id);
	}

	function threadLabelText(th) {
		if (th.title) return th.title;
		if (th.kind === 'default') return $t('threads.defaultTitle');
		if (th.kind === 'issue') return $t('threads.issueTitle', { id: th.issue_id });
		return $t('threads.untitled');
	}

	function threadTitle(threadId) {
		const th = historyThreads.find((x) => x.id === threadId);
		if (!th) return threadId ? `#${threadId}` : '';
		return threadLabelText(th);
	}

	function onThreadFilterChange(e) {
		threadFilter = e.target.value ? Number(e.target.value) : '';
		taskPage = 1;
		loadTasks();
	}

	// Wiki functions
	async function loadWikiPages() {
		const res = await apiGet(`/api/wiki/pages?project=${encodeURIComponent(projectName)}`);
		if (res?.data) {
			// 왼쪽 페이지 목록: API가 최근 작성순(created_at DESC)으로 반환한다.
			wikiPages = res.data;
			if (wikiPages.length > 0 && !wikiSelectedPage) {
				selectWikiPage(wikiPages[0]);
			}
		}
		wikiLoaded = true;
	}

	function selectWikiPage(page) {
		wikiSelectedPage = page;
		wikiEditing = false;
	}

	function toggleWikiNav() {
		wikiNavCollapsed = !wikiNavCollapsed;
		try {
			localStorage.setItem(WIKI_NAV_KEY, wikiNavCollapsed ? '1' : '0');
		} catch {
			/* ignore */
		}
	}

	function openWikiEdit() {
		if (!wikiSelectedPage) return;
		wikiEditing = true;
		wikiEditContent = wikiSelectedPage.content || '';
		wikiEditTitle = wikiSelectedPage.title || '';
	}

	function closeWikiEdit() {
		wikiEditing = false;
		wikiEditContent = '';
		wikiEditTitle = '';
	}

	async function saveWikiPage() {
		if (!wikiSelectedPage) return;
		const slug = wikiSelectedPage.slug;
		const res = await apiPut(`/api/wiki/pages/${encodeURIComponent(slug)}?project=${encodeURIComponent(projectName)}`, {
			content: wikiEditContent,
			title: wikiEditTitle
		});
		if (res?.success) {
			wikiEditing = false;
			await loadWikiPages();
			const updated = wikiPages.find((p) => p.slug === slug);
			if (updated) selectWikiPage(updated);
		}
	}

	function onTaskPageChange(p) {
		taskPage = p;
		loadTasks();
	}

	function onTaskSearch(e) {
		if (e.key === 'Enter') {
			taskPage = 1;
			loadTasks();
		}
	}

	function truncate(s, max) {
		if (!s) return '';
		return s.length > max ? s.slice(0, max) + '...' : s;
	}

	function truncateModel(label) {
		if (!label) return '';
		// "devstral-small-2 (local-llm/devstral-small-2)" → "devstral-small-2"
		const paren = label.indexOf(' (');
		if (paren !== -1) return label.slice(0, paren);
		// "local-llm / devstral-small-2" → "devstral-small-2"
		const sep = label.indexOf(' / ');
		if (sep !== -1) return label.slice(sep + 3);
		// "local-llm/devstral-small-2" → "devstral-small-2"
		const slash = label.indexOf('/');
		if (slash !== -1) return label.slice(slash + 1);
		return label;
	}

	// Compact, fixed-width stamp for list columns: "22 Oct 23:26".
	function formatTime(ts) {
		if (!ts) return '';
		const d = new Date(String(ts).replace(' ', 'T'));
		if (isNaN(d)) return ts;
		const sameYear = d.getFullYear() === new Date().getFullYear();
		const date = d.toLocaleDateString('en-GB', sameYear ? { day: '2-digit', month: 'short' } : { day: '2-digit', month: 'short', year: '2-digit' });
		const time = d.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit' });
		return `${date} ${time}`;
	}

	// Schedule functions
	async function loadSchedules() {
		const res = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/schedules`);
		if (res?.data) {
			projectSchedules = res.data;
		}
		schedulesLoaded = true;
	}

	function openScheduleCreate() {
		editingSchedule = null;
		showScheduleForm = true;
	}

	function openScheduleEdit(sc) {
		editingSchedule = sc;
		showScheduleForm = true;
	}

	function closeScheduleForm() {
		showScheduleForm = false;
		editingSchedule = null;
	}

	async function handleScheduleSave(data) {
		if (editingSchedule) {
			const res = await apiPatch(`/api/projects/${encodeURIComponent(projectName)}/schedules/${editingSchedule.id}`, data);
			if (!res?.success) throw new Error(res?.message || 'Failed to update');
		} else {
			const res = await apiPost(`/api/projects/${encodeURIComponent(projectName)}/schedules`, data);
			if (!res?.success) throw new Error(res?.message || 'Failed to create');
		}
		closeScheduleForm();
		await loadSchedules();
	}

	async function toggleSchedule(sc) {
		await apiPatch(`/api/projects/${encodeURIComponent(projectName)}/schedules/${sc.id}`, { enabled: !sc.enabled });
		await loadSchedules();
	}

	async function deleteProjectSchedule(sc) {
		if (!confirm(`Delete schedule "${sc.name}"?`)) return;
		await apiDelete(`/api/projects/${encodeURIComponent(projectName)}/schedules/${sc.id}`);
		await loadSchedules();
	}

	async function runScheduleNow(sc) {
		await apiPost(`/api/projects/${encodeURIComponent(projectName)}/schedules/${sc.id}/run`, {});
		await loadSchedules();
	}

	function formatScheduleExpr(sc) {
		if (sc.schedule_type === 'cron') return sc.cron_expr;
		const secs = sc.interval_seconds;
		if (secs >= 86400 && secs % 86400 === 0) return `Every ${secs / 86400}d`;
		if (secs >= 3600 && secs % 3600 === 0) return `Every ${secs / 3600}h`;
		return `Every ${secs / 60}m`;
	}

	// Skill functions
	async function loadProjectSkills() {
		const res = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/skills`);
		if (res?.data) {
			projectSkills = res.data;
		}
		skillsLoaded = true;
	}

	function openSkillCreate() {
		editingSkillItem = null;
		showSkillForm = true;
	}

	function openSkillEdit(sk) {
		editingSkillItem = sk;
		showSkillForm = true;
	}

	function closeSkillForm() {
		showSkillForm = false;
		editingSkillItem = null;
	}

	async function handleSkillSave(data) {
		if (editingSkillItem) {
			const res = await apiPatch(`/api/skills/${editingSkillItem.id}`, data);
			if (!res?.success) throw new Error(res?.message || 'Failed to update');
		} else {
			const res = await apiPost(`/api/projects/${encodeURIComponent(projectName)}/skills`, data);
			if (!res?.success) throw new Error(res?.message || 'Failed to create');
		}
		closeSkillForm();
		await loadProjectSkills();
	}

	async function toggleSkill(sk) {
		await apiPatch(`/api/skills/${sk.id}`, { enabled: !sk.enabled });
		await loadProjectSkills();
	}

	async function deleteProjectSkill(sk) {
		if (!confirm(`Delete skill "${sk.name}"?`)) return;
		await apiDelete(`/api/skills/${sk.id}`);
		await loadProjectSkills();
	}
</script>

{#if loading}
	<div class="project-page">
		<p class="text-muted">Loading...</p>
	</div>
{:else if !project}
	<div class="project-page">
		<div class="card empty-state">
			<p>Project "{projectName}" not found.</p>
			<a href="/projects" class="btn btn-primary">Back to Projects</a>
		</div>
	</div>
{:else}
	<div class="project-page">
		<!-- Header: breadcrumb, serif name, path · sheep + provider controls -->
		<header class="project-head">
			<div class="ph-main">
				<a href="/projects" class="crumb" aria-label="Back to Projects">
					<Icon name="arrow-left" size={13} />
					<span>Projects</span>
				</a>
				<div class="ph-title-row">
					<h1 class="project-title" title={project.path}>{project.name}</h1>
					{#if project.repo_url}
						<a href={project.repo_url} target="_blank" rel="noopener noreferrer" class="icon-link" title="Open on GitHub" aria-label="Open on GitHub">
							<Icon name="github" size={15} />
						</a>
					{/if}
				</div>
				<p class="ph-meta">
					<span class="header-path mono" title={project.path}>{project.path}</span>
					{#if project.description}
						<span class="header-desc" title={project.description}>{project.description}</span>
					{/if}
				</p>
			</div>
			<div class="header-status">
				{#if (project.parallelism ?? 1) >= 2}
					<span class="parallel-pill mono num" title={$t('project.parallelismPillTitle')}>
						{$t('project.runningOfParallel', { running: runningCount, max: project.parallelism })}
					</span>
				{/if}
				{#if hasRunningTask && runningSheepName}
					<div class="sheep-pill" class:working={true}>
						<span class="sheep-ava" aria-hidden="true">{[...runningSheepName][0]}</span>
						<span class="sheep-label">{runningSheepName}</span>
						<StatusBadge status="working" taskId={runningTaskId} />
					</div>
				{:else}
					<span class="no-sheep">{$t('project.autoAssignNote')}</span>
				{/if}
				<div class="controls">
					<label class="ctl ctl-provider" title={$t('project.providerTitle')}>
						<span class="ctl-label">{$t('project.provider')}</span>
						<select class="provider-select" value={project.default_provider || ''} aria-label={$t('project.provider')}
							onchange={changeDefaultProvider}>
							<option value="">{$t('project.followGlobal')}</option>
							{#each PROVIDER_OPTIONS as opt}
								{#if providerEnabled[opt.value] !== false || (project.default_provider || globalDefaultProvider) === opt.value}
									<option value={opt.value}>{opt.label}{providerEnabled[opt.value] === false ? ' (off)' : ''}</option>
								{/if}
							{/each}
						</select>
					</label>
					{#if providerHasModel}
						<label class="ctl" title={$t('project.modelTitle')}>
							<span class="ctl-label">{$t('project.model')}</span>
							<select class="provider-select model-select" value={project.default_model || ''} onchange={changeDefaultModel} aria-label={$t('project.model')}>
								<option value="">{$t('project.modelDefault')}</option>
								{#each activeModelOptions as opt}
									{#if opt.id}
										<option value={opt.id} title={opt.label}>{truncateModel(opt.label)}</option>
									{/if}
								{/each}
							</select>
						</label>
					{/if}
					{#if providerHasThinking}
						<label class="thinking-toggle" title="Enable reasoning for this project">
							<input
								type="checkbox"
								class="switch"
								checked={thinkingChecked}
								onchange={toggleThinking}
							/>
							<span>Thinking</span>
						</label>
					{/if}
				</div>
			</div>
		</header>

		<!-- Tabs -->
		<PageTabs tabs={pageTabs} value={activeTab} onChange={switchTab} ariaLabel="Project sections" />

		<!-- Content area -->
		<div class="content-area" class:has-input={activeTab === 'output'}>
			<!-- Live Output tab: one tab (and buffer) per conversation (#21) -->
			{#if activeTab === 'output'}
				<ThreadTabs
					threads={threadTabs}
					activeId={activeThreadId}
					onChange={selectThread}
					onOpen={openThread}
					loadPage={loadThreadPage}
					onCreate={createThread}
					onRename={renameThread}
					onClose={closeThread}
					onReopen={reopenThread}
					onMergeBadge={openMergePanel}
				/>
				{#if mergePanelThread}
					<MergeStatusPanel
						thread={mergePanelThread}
						onAction={(kind) => runThreadMergeAction(mergePanelThread.id, kind)}
						onClose={() => { mergePanelId = null; }}
					/>
				{/if}
				{#if waitingThread}
					<div class="wait-banner" role="status">
						<Icon name="hourglass" size={14} />
						<strong>{$t('threads.wait.title', { count: waitingThread.pending_count })}</strong>
						<span class="wait-reason">{$t(`threads.wait.reason.${waitingThread.wait?.reason || 'unknown'}`, { limit: waitingThread.wait?.limit, detail: waitingThread.wait?.detail })}</span>
						{#if waitingThread.wait?.reason === 'project_parallelism' && project.parallel_supported}
							<button class="btn btn-xs" onclick={() => switchTab('settings')}>{$t('threads.wait.raiseParallelism')}</button>
						{/if}
						{#if waitingTasks.length > 0}
							<ul class="wait-tasks">
								{#each waitingTasks as wt (wt.id)}
									<li><span class="mono num">#{wt.id}</span> {wt.prompt}</li>
								{/each}
							</ul>
						{/if}
					</div>
				{/if}
				<div class="output-fill" role="tabpanel" id="thread-panel" aria-labelledby={activeThreadId ? `threadtab-${activeThreadId}` : undefined}>
					<ThreadPane lines={activeLines} magi={effectiveProvider === 'magi'} />
				</div>
			{/if}

			<!-- Task History tab -->
			{#if activeTab === 'history'}
				<div class="history-fill">
					<div class="task-search">
						<input
							class="input input-search task-search-input"
							type="text"
							placeholder="Search tasks..."
							bind:value={taskSearchQuery}
							onkeydown={onTaskSearch}
						/>
						<select
							class="input task-thread-filter"
							value={threadFilter}
							onchange={onThreadFilterChange}
							aria-label={$t('history.threadFilter')}
						>
							<option value="">{$t('history.allThreads')}</option>
							{#each historyThreads as th (th.id)}
								<option value={th.id}>{threadLabelText(th)}{th.status === 'closed' ? ` · ${$t('threads.status.closed')}` : ''}</option>
							{/each}
						</select>
					</div>
					{#if !tasksLoaded}
						<p class="text-muted">Loading tasks...</p>
					{:else if tasks.length === 0}
						<p class="text-muted">{taskSearchQuery ? 'No matching tasks' : 'No tasks yet'}</p>
					{:else}
						<div class="task-list">
							{#each tasks as t (t.id)}
								{@const canRetry = t.status === 'failed' || t.status === 'stopped'}
								<a href="/tasks/{t.id}?from=project" class="task-history-item">
									<div class="task-row">
										<span class="task-id mono num">#{t.id}</span>
										<span class="task-status"><StatusBadge status={t.status} /></span>
										<span class="task-prompt-text">{truncate(t.prompt, 120)}</span>
										<span class="task-thread-cell" title={threadTitle(t.thread_id)}>{threadTitle(t.thread_id)}</span>
										<span class="task-duration mono num" title="Execution time">
											{#if t.duration_sec > 0}
												{@const dur = t.duration_sec}
												{String(Math.floor(dur / 3600)).padStart(2, '0')}:{String(Math.floor((dur % 3600) / 60)).padStart(2, '0')}:{String(dur % 60).padStart(2, '0')}
											{/if}
										</span>
										<span class="task-tokens mono num" title="Tokens">
											{#if t.prompt_tokens > 0 || t.completion_tokens > 0}
												{((t.prompt_tokens || 0) + (t.completion_tokens || 0)).toLocaleString()}
											{/if}
										</span>
										<span class="task-model-cell">
											{#if t.model}
												<span class="task-model mono" title={t.model}>{truncateModel(t.model)}</span>
											{/if}
										</span>
										<span class="task-time mono num" title={t.created_at}>{formatTime(t.created_at)}</span>
									</div>
									{#if t.summary || canRetry || t.status === 'pending'}
										<div class="task-sub">
											<span class="task-summary-text">{t.summary ? truncate(t.summary, 160) : ''}</span>
											<span class="task-actions">
												{#if t.status === 'pending'}
													<button class="cancel-btn" onclick={(e) => cancelPendingTask(e, t.id)}
														disabled={cancellingId === t.id}>
														{cancellingId === t.id ? '…' : 'Cancel'}
													</button>
												{/if}
												{#if canRetry}
													<span class="retry-group" class:busy={retryingId === t.id || retryFromId === t.id || deletingId === t.id}>
														<button class="retry-btn" onclick={(e) => retryTask(e, t.id)}
															disabled={retryingId === t.id}>
															<Icon name="rotate-ccw" size={11} stroke={2.2} />
															{retryingId === t.id ? '…' : 'Retry'}
														</button>
														<button class="retry-from-btn" onclick={(e) => retryFromTask(e, t.id)}
															disabled={retryFromId === t.id}>
															{retryFromId === t.id ? '…' : 'Retry All'}
														</button>
														<button class="delete-btn" onclick={(e) => deleteTask(e, t.id)}
															disabled={deletingId === t.id} title="Delete task" aria-label="Delete task #{t.id}">
															{#if deletingId === t.id}…{:else}<Icon name="trash" size={12} />{/if}
														</button>
													</span>
												{/if}
											</span>
										</div>
									{/if}
								</a>
							{/each}
						</div>
						{#if taskTotalPages > 1}
							<Pagination page={taskPage} totalPages={taskTotalPages}
								total={taskTotal} limit={taskLimit} onChange={onTaskPageChange} />
						{/if}
					{/if}
				</div>
			{/if}

			<!-- Files tab -->
			{#if activeTab === 'files'}
				<div class="files-fill">
					{#key filesKey}
						<FileBrowser {projectName} />
					{/key}
				</div>
			{/if}

			<!-- Git tab -->
			{#if activeTab === 'git'}
				<div class="git-fill">
					<GitGraph {projectName} />
				</div>
			{/if}

			<!-- Schedules tab -->
			{#if activeTab === 'schedules'}
				<div class="schedules-fill">
					<div class="schedules-header">
						<button class="btn btn-primary" onclick={openScheduleCreate}>+ New Schedule</button>
					</div>

					{#if !schedulesLoaded}
						<p class="text-muted">Loading schedules...</p>
					{:else if projectSchedules.length === 0 && !showScheduleForm}
						<p class="text-muted">No schedules for this project.</p>
					{:else}
						<div class="schedule-list-compact">
							{#each projectSchedules as sc (sc.id)}
								<div class="card schedule-card" class:disabled-card={!sc.enabled}>
									<div class="sc-row">
										<span class="sc-name">{sc.name}</span>
										<span class="sc-badge" class:cron-badge={sc.schedule_type === 'cron'}>{sc.schedule_type}</span>
										<span class="sc-expr mono">{formatScheduleExpr(sc)}</span>
										<div class="sc-actions">
											<button class="btn btn-xs" onclick={() => runScheduleNow(sc)}>Run</button>
											<button class="btn btn-xs" onclick={() => toggleSchedule(sc)}>{sc.enabled ? 'Off' : 'On'}</button>
											<button class="btn btn-xs" onclick={() => openScheduleEdit(sc)}>Edit</button>
											<button class="btn btn-xs btn-danger-xs" onclick={() => deleteProjectSchedule(sc)}>Del</button>
										</div>
									</div>
									<div class="sc-prompt">{truncate(sc.prompt, 100)}</div>
									<div class="sc-meta">
										{#if sc.next_run}<span>Next: {formatDateTime(sc.next_run)}</span>{/if}
										{#if sc.last_run}<span>Last: {formatDateTime(sc.last_run)}</span>{/if}
									</div>
								</div>
							{/each}
						</div>
					{/if}

					{#if showScheduleForm}
						<!-- Form modal — only Close/Cancel closes (no outside-click dismiss) -->
						<div class="modal-overlay">
							<div class="modal-content card">
								<div class="modal-hdr">
									<h2>{editingSchedule ? 'Edit Schedule' : 'New Schedule'}</h2>
									<button class="btn" onclick={closeScheduleForm}>Close</button>
								</div>
								<ScheduleForm
									schedule={editingSchedule}
									fixedProject={projectName}
									onSave={handleScheduleSave}
									onCancel={closeScheduleForm}
								/>
							</div>
						</div>
					{/if}
				</div>
			{/if}

			<!-- Issues tab -->
			{#if activeTab === 'issues'}
				<div class="issues-fill">
					<IssueTab {projectName} />
				</div>
			{/if}

			<!-- Wiki tab -->
			{#if activeTab === 'wiki'}
				<div class="wiki-fill">
					<div class="wiki-layout" class:nav-collapsed={wikiNavCollapsed}>
						<nav class="wiki-sidebar" aria-label="Wiki pages">
							<div class="wiki-sidebar-hdr">
								{#if !wikiNavCollapsed}
									<span class="wiki-sidebar-title">Pages</span>
								{/if}
								<button
									type="button"
									class="wiki-nav-toggle"
									onclick={toggleWikiNav}
									title={wikiNavCollapsed ? $t('wiki.expandNav') : $t('wiki.collapseNav')}
									aria-label={wikiNavCollapsed ? $t('wiki.expandNav') : $t('wiki.collapseNav')}
									aria-expanded={!wikiNavCollapsed}
								>
									<Icon name={wikiNavCollapsed ? 'chevron-right' : 'chevron-left'} size={16} />
								</button>
							</div>
							{#if !wikiNavCollapsed}
								{#if !wikiLoaded}
									<p class="text-muted wiki-sidebar-empty">Loading...</p>
								{:else if wikiPages.length === 0}
									<p class="text-muted wiki-sidebar-empty">No wiki pages yet.</p>
								{:else}
									{#each wikiPages as page (page.slug)}
										<button
											type="button"
											class="wiki-page-item"
											class:active={wikiSelectedPage && wikiSelectedPage.slug === page.slug}
											onclick={() => selectWikiPage(page)}
										>
											<span class="wiki-page-slug">{page.title || page.slug}</span>
											<span class="wiki-page-cat-badge">{page.category}</span>
										</button>
									{/each}
								{/if}
							{/if}
						</nav>

						<div class="wiki-main">
							{#if !wikiSelectedPage}
								<p class="text-muted">Select a page to view.</p>
							{:else if wikiEditing}
								<div class="wiki-editor">
									<div class="wiki-editor-hdr">
										<input
											class="input wiki-title-input"
											type="text"
											bind:value={wikiEditTitle}
											placeholder="Page title"
										/>
										<div class="wiki-editor-actions">
											<button class="btn btn-sm" onclick={closeWikiEdit}>Cancel</button>
											<button class="btn btn-sm btn-primary" onclick={saveWikiPage}>Save</button>
										</div>
									</div>
									<textarea
										class="wiki-content-textarea"
										bind:value={wikiEditContent}
										placeholder="Write in Markdown..."
									></textarea>
								</div>
							{:else}
								<div class="wiki-viewer">
									<div class="wiki-viewer-hdr">
										<div>
											<h2 class="wiki-page-title">{wikiSelectedPage.title}</h2>
											<div class="wiki-page-meta">
												<span class="wiki-page-cat-badge">{wikiSelectedPage.category}</span>
												{#if wikiSelectedPage.tags?.length > 0}
													{#each wikiSelectedPage.tags as tag}
														<span class="wiki-tag">{tag}</span>
													{/each}
												{/if}
											</div>
										</div>
										<button class="btn btn-sm btn-primary" onclick={openWikiEdit}>Edit</button>
									</div>
									<div class="wiki-content-body">
										<MarkdownBody text={wikiSelectedPage.content || ''} />
									</div>
								</div>
							{/if}
						</div>
					</div>
				</div>
			{/if}

			<!-- Skills tab -->
			{#if activeTab === 'skills'}
				<div class="schedules-fill">
					<div class="schedules-header">
						<button class="btn btn-primary" onclick={openSkillCreate}>+ New Skill</button>
					</div>

					{#if !skillsLoaded}
						<p class="text-muted">Loading skills...</p>
					{:else if projectSkills.length === 0 && !showSkillForm}
						<p class="text-muted">No skills for this project.</p>
					{:else}
						<div class="schedule-list-compact">
							{#each projectSkills as sk (sk.id)}
								<div class="card schedule-card" class:disabled-card={!sk.enabled}>
									<div class="sc-row">
										<span class="sc-name">{sk.name}</span>
										{#if sk.bundled}
											<span class="sc-badge sc-bundled">bundled</span>
										{/if}
										<div class="sc-actions">
											<button class="btn btn-xs" onclick={() => toggleSkill(sk)}>{sk.enabled ? 'Off' : 'On'}</button>
											<button class="btn btn-xs" onclick={() => openSkillEdit(sk)}>Edit</button>
											{#if !sk.bundled}
												<button class="btn btn-xs btn-danger-xs" onclick={() => deleteProjectSkill(sk)}>Del</button>
											{/if}
										</div>
									</div>
									{#if sk.description}
										<div class="sc-prompt">{sk.description}</div>
									{/if}
									<div class="sc-meta">
										{#if sk.tags?.length > 0}
											{#each sk.tags as tag}
												<span class="sc-tag">{tag}</span>
											{/each}
										{/if}
									</div>
								</div>
							{/each}
						</div>
					{/if}

					{#if showSkillForm}
						<!-- Form modal — only Close/Cancel closes (no outside-click dismiss) -->
						<div class="modal-overlay">
							<div class="modal-content card">
								<div class="modal-hdr">
									<h2>{editingSkillItem ? 'Edit Skill' : 'New Skill'}</h2>
									<button class="btn" onclick={closeSkillForm}>Close</button>
								</div>
								<SkillForm
									skill={editingSkillItem}
									fixedProject={projectName}
									fixedScope="project"
									onSave={handleSkillSave}
									onCancel={closeSkillForm}
								/>
							</div>
						</div>
					{/if}
				</div>
			{/if}

			<!-- Settings tab -->
			{#if activeTab === 'settings'}
				<div class="schedules-fill">
					<h3>Project Settings</h3>
					<ProjectSettings projectName={projectName} />
				</div>
			{/if}
		</div>
		{#if activeTab === 'output'}
			<div class="command-bar card">
				{#if !hasSheepForProvider}
					<!-- #11: the pool has no sheep for the project's provider, so a
					     sent task would fail. Point at the sheep manager instead. -->
					<div class="no-sheep-banner" role="alert">
						<Icon name="alert-triangle" size={14} />
						<span>{$t('project.noSheepForProvider', { provider: effectiveProvider })}</span>
						<a href="/sheep">{$t('project.manageSheep')}</a>
					</div>
				{/if}
				<CommandInput
					projectName={project.name}
					threadId={activeThreadId}
					runningSheepName={runningSheepName}
					isWorking={hasRunningTask}
					thinking={providerHasThinking ? thinkingChecked : null}
					onSubmitted={() => loadThreads()}
				/>
			</div>
		{/if}
	</div>
{/if}

<style>
	/* Full-height app page: header + tabs + scroll pane + command bar.
	   The layout shrinks its own padding for this route (see +layout). */
	.project-page {
		display: flex;
		flex-direction: column;
		height: calc(100dvh - var(--page-pad-top) - var(--page-pad-bottom));
		min-height: 420px;
		overflow: hidden;
	}

	/* ---------- Header ---------- */
	.project-head {
		display: flex;
		align-items: flex-end;
		justify-content: space-between;
		gap: 12px 24px;
		flex-shrink: 0;
		padding-bottom: 18px;
		animation: rise-in var(--dur-3) var(--ease-out) backwards;
	}

	.ph-main {
		display: flex;
		flex-direction: column;
		gap: 8px;
		min-width: 0;
		flex: 1;
	}

	.crumb {
		align-self: flex-start;
		display: inline-flex;
		align-items: center;
		gap: 6px;
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		letter-spacing: var(--tracking-caps);
		text-transform: uppercase;
		color: var(--text-tertiary);
		text-decoration: none;
	}

	.crumb:hover {
		color: var(--highlight);
		text-decoration: none;
	}

	.ph-title-row {
		display: flex;
		align-items: center;
		gap: 12px;
		min-width: 0;
	}

	/* 24px: crisp for Press Start 2P and a Galmuri11 (Hangul) project name */
	.project-title {
		font-family: var(--font-display);
		font-size: var(--fs-2xl);
		font-weight: 400;
		line-height: 1.5;
		letter-spacing: 0;
		text-shadow: 4px 4px 0 #000;
		margin: 0;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.icon-link {
		flex-shrink: 0;
		display: grid;
		place-items: center;
		width: 30px;
		height: 30px;
		border-radius: 0;
		color: var(--text-secondary);
		box-shadow: inset 0 0 0 2px #000;
	}

	.icon-link:hover {
		color: var(--text-primary);
		background: var(--bg-hover);
		box-shadow: inset 0 0 0 2px var(--hi);
	}

	.ph-meta {
		display: flex;
		align-items: baseline;
		gap: 10px;
		min-width: 0;
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
	}

	.header-path {
		flex-shrink: 1;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		font-size: var(--fs-2xs);
	}

	.header-desc {
		flex-shrink: 2;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		color: var(--text-secondary);
	}

	.header-desc::before {
		content: '';
		display: inline-block;
		width: 3px;
		height: 3px;
		margin: 0 10px 2px 0;
		border-radius: 0;
		background: var(--text-tertiary);
		vertical-align: middle;
	}

	.header-status {
		display: flex;
		flex-direction: column;
		align-items: flex-end;
		gap: 10px;
		flex-shrink: 0;
	}

	.sheep-pill {
		display: inline-flex;
		align-items: center;
		gap: 8px;
		padding: 3px 4px 3px 3px;
		border-radius: 0;
		background: var(--well);
		box-shadow: inset 0 0 0 2px #000;
	}

	.parallel-pill {
		display: inline-flex;
		align-items: center;
		padding: 3px 8px;
		font-size: var(--fs-xs);
		color: var(--text-secondary);
		background: var(--well);
		box-shadow: inset 0 0 0 2px #000;
	}

	.sheep-pill.working {
		box-shadow: inset 0 0 0 2px var(--live);
	}

	.sheep-ava {
		display: grid;
		place-items: center;
		width: 22px;
		height: 22px;
		border-radius: 0;
		background: var(--p-dgray);
		color: var(--text-primary);
		font-size: var(--fs-2xs);
		font-weight: var(--fw-semibold);
	}

	.sheep-pill.working .sheep-ava {
		background: var(--live);
		color: #000;
	}

	.sheep-label {
		font-weight: var(--fw-medium);
		font-size: var(--fs-sm);
		color: var(--text-primary);
	}

	.controls {
		display: flex;
		align-items: center;
		gap: 6px;
	}

	.ctl {
		position: relative;
		display: inline-flex;
		align-items: center;
	}

	.ctl-label {
		position: absolute;
		left: 10px;
		top: 50%;
		transform: translateY(-50%);
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		letter-spacing: var(--tracking-caps);
		text-transform: uppercase;
		color: var(--text-tertiary);
		pointer-events: none;
	}

	.provider-select {
		height: 30px;
		padding: 0 28px 0 72px;
		font-size: var(--fs-xs);
		font-weight: var(--fw-medium);
		border-radius: 0;
		background-color: var(--bg-input);
		background-position: right 9px center;
		max-width: 260px;
	}

	.model-select {
		padding-left: 58px;
	}

	.thinking-toggle {
		display: inline-flex;
		align-items: center;
		gap: 8px;
		height: 30px;
		padding: 0 10px;
		font-size: var(--fs-xs);
		font-weight: var(--fw-medium);
		color: var(--text-secondary);
		border-radius: 0;
		box-shadow: inset 0 0 0 2px #000;
		background: var(--well);
		cursor: pointer;
		user-select: none;
		transition: box-shadow var(--dur-1) steps(2), color var(--dur-1) steps(2);
	}

	.thinking-toggle:hover {
		color: var(--text-primary);
		box-shadow: inset 0 0 0 2px var(--hi);
	}

	.no-sheep {
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
		font-style: normal;
	}

	/* Content area: fills remaining space */
	.content-area {
		flex: 1;
		min-height: 0;
		overflow: hidden;
		display: flex;
		flex-direction: column;
	}

	.output-fill {
		flex: 1;
		min-height: 0;
		overflow: hidden;
		display: flex;
		flex-direction: column;
	}

	.output-fill :global(.output-viewer) {
		flex: 1;
		max-height: none !important;
		min-height: 0;
	}

	.task-search {
		flex-shrink: 0;
		padding: 2px 0 12px;
		display: flex;
		gap: 8px;
		align-items: center;
		flex-wrap: wrap;
	}

	.task-search-input {
		width: 100%;
		max-width: 420px;
		font-size: var(--fs-sm);
		padding-top: 7px;
		padding-bottom: 7px;
	}

	.task-thread-filter {
		font-size: var(--fs-sm);
		padding-top: 7px;
		padding-bottom: 7px;
		max-width: 220px;
		min-width: 140px;
	}

	.history-fill {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		padding: 2px 2px 8px;
	}

	/* Task list — one quiet surface, rows divided by hairlines */
	.task-list {
		display: flex;
		flex-direction: column;
		padding: 4px;
		border: 1px solid var(--border);
		border-radius: 0;
		background: var(--bg-2);
	}

	.task-history-item {
		display: block;
		padding: 11px 14px;
		border: none;
		border-radius: 0;
		background: transparent;
		box-shadow: none;
		color: inherit;
		text-decoration: none;
		transition: background var(--dur-1) steps(2);
	}

	.task-history-item + .task-history-item {
		box-shadow: 0 -2px 0 0 var(--lo);
	}

	.task-history-item:hover {
		background: var(--bg-3);
		color: inherit;
		text-decoration: none;
	}

	.task-row {
		display: grid;
		grid-template-columns: 52px 100px minmax(0, 1fr) 120px 62px 88px 150px 96px;
		align-items: center;
		gap: 12px;
	}

	.task-thread-cell {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.task-id {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
	}

	.task-status {
		display: flex;
	}

	.task-duration,
	.task-tokens,
	.task-time {
		text-align: right;
	}

	.task-model-cell {
		display: flex;
		justify-content: flex-end;
		min-width: 0;
	}

	.task-sub {
		display: flex;
		align-items: center;
		gap: 12px;
		margin: 6px 0 0 164px;
		min-width: 0;
	}

	.task-actions {
		display: inline-flex;
		gap: 4px;
		margin-left: auto;
		flex-shrink: 0;
	}

	.task-prompt-text {
		flex: 1;
		font-size: var(--fs-sm);
		color: var(--text-primary);
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.task-duration,
	.task-tokens,
	.task-model,
	.task-time {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
		flex-shrink: 0;
	}

	.task-model {
		max-width: 160px;
		padding: 0 7px;
		line-height: 18px;
		border-radius: 0;
		background: var(--well);
		box-shadow: inset 0 0 0 2px #000;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.task-summary-text {
		flex: 1;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		font-size: var(--fs-xs);
		line-height: 1.45;
		color: var(--text-secondary);
	}

	/* Retry controls repeat on every failed row, so on pointer devices they stay
	   out of the way until the row is hovered or focused. */
	.retry-group {
		display: inline-flex;
		gap: 4px;
	}

	@media (hover: hover) {
		.retry-group {
			opacity: 0;
			transform: translateX(4px);
			transition: opacity var(--dur-2) steps(2), transform var(--dur-2) var(--ease-out);
		}

		.task-history-item:hover .retry-group,
		.task-history-item:focus-within .retry-group,
		.retry-group.busy {
			opacity: 1;
			transform: none;
		}
	}

	.retry-btn, .retry-from-btn, .cancel-btn, .delete-btn {
		display: inline-flex;
		align-items: center;
		gap: 4px;
		height: 22px;
		padding: 0 8px;
		font-size: var(--fs-2xs);
		font-weight: var(--fw-medium);
		border: 1px solid var(--border);
		border-radius: 0;
		background: var(--bg-3);
		color: var(--text-primary);
		cursor: pointer;
		flex-shrink: 0;
		transition: background var(--dur-1) steps(2), border-color var(--dur-1) steps(2), color var(--dur-1) steps(2);
	}
	.retry-btn:hover, .retry-from-btn:hover {
		background: var(--bg-4);
		border-color: var(--border-strong);
	}
	.retry-btn {
		color: var(--accent);
		border-color: var(--accent-line);
		background: var(--accent-soft);
	}
	.retry-btn:disabled, .retry-from-btn:disabled, .cancel-btn:disabled, .delete-btn:disabled {
		opacity: 0.5;
		cursor: default;
	}
	.retry-from-btn {
		color: var(--text-secondary);
	}
	.cancel-btn,
	.delete-btn {
		color: var(--danger-text);
		border-color: var(--danger-line);
		background: transparent;
	}

	.delete-btn {
		padding: 0 6px;
	}
	.cancel-btn:hover,
	.delete-btn:hover {
		background: var(--danger-soft);
	}

	/* Command bar: pinned under the output */
	.command-bar {
		flex-shrink: 0;
		margin-top: 12px;
		padding: 8px;
		border-radius: 0;
		background: var(--bg-2);
		box-shadow: var(--px-ring), var(--px-bevel), var(--shadow-2);
	}

	/* #11: pool has no sheep for the project's provider — warn above the input */
	.no-sheep-banner {
		display: flex;
		align-items: center;
		gap: 8px;
		flex-wrap: wrap;
		margin-bottom: 8px;
		padding: 8px 12px;
		background: var(--warning-soft);
		box-shadow: inset 0 0 0 2px var(--warning);
		color: var(--warning);
		font-size: var(--fs-xs);
	}

	.wait-banner {
		display: flex;
		align-items: center;
		gap: 8px;
		flex-wrap: wrap;
		margin-bottom: 8px;
		padding: 8px 12px;
		background: var(--warning-soft);
		box-shadow: inset 0 0 0 2px var(--warning);
		color: var(--warning);
		font-size: var(--fs-xs);
	}

	.wait-reason {
		color: var(--text-secondary);
	}

	.wait-tasks {
		flex-basis: 100%;
		margin: 0;
		padding: 0;
		list-style: none;
		color: var(--text-secondary);
	}

	.wait-tasks li {
		overflow: hidden;
		white-space: nowrap;
		text-overflow: ellipsis;
	}

	.no-sheep-banner a {
		color: var(--highlight);
		font-weight: var(--fw-medium);
	}

	.empty-state {
		display: flex;
		flex-direction: column;
		align-items: center;
		gap: 16px;
		text-align: center;
		padding: 56px 20px;
	}

	/* Git tab */
	.git-fill {
		flex: 1;
		min-height: 0;
		overflow: hidden;
		display: flex;
		flex-direction: column;
	}

	/* Files tab */
	.files-fill {
		flex: 1;
		min-height: 0;
		overflow: hidden;
		display: flex;
		flex-direction: column;
	}

	@media (max-width: 1200px) {
		.task-row {
			grid-template-columns: 52px 100px minmax(0, 1fr) 110px 62px 88px 96px;
		}

		.task-model-cell {
			display: none;
		}
	}

	@media (max-width: 960px) {
		.project-head {
			flex-direction: column;
			align-items: stretch;
		}

		.header-status {
			flex-direction: row;
			flex-wrap: wrap;
			align-items: center;
			justify-content: space-between;
		}
	}

	@media (max-width: 768px) {
		.project-page {
			height: calc(100dvh - var(--mobile-topbar-h) - var(--page-pad-top) - var(--page-pad-bottom));
			min-height: 360px;
			overflow-x: hidden;
		}

		.project-head {
			gap: 10px;
			padding-bottom: 12px;
		}

		.project-title {
			font-size: var(--fs-lg);
		}

		.header-desc {
			display: none;
		}

		.controls {
			flex-wrap: wrap;
		}

		.provider-select {
			height: 34px;
			max-width: 46vw;
		}

		.task-history-item {
			padding: 10px;
		}

		.task-row {
			grid-template-columns: auto auto minmax(0, 1fr);
			gap: 8px;
		}

		.task-row .task-prompt-text {
			grid-column: 1 / -1;
			white-space: normal;
			display: -webkit-box;
			-webkit-line-clamp: 2;
			-webkit-box-orient: vertical;
		}

		.task-duration,
		.task-tokens,
		.task-model-cell,
		.task-thread-cell {
			display: none;
		}

		.task-time {
			grid-row: 1;
			grid-column: 3;
		}

		.task-sub {
			margin-left: 0;
			flex-wrap: wrap;
		}

		.command-bar {
			margin-top: 8px;
			padding: 6px;
		}
	}

	/* Short screens (square phones such as the Titan 2, landscape phones):
	   height goes to the output pane. The header folds into one row — back
	   arrow, name, sheep, provider — and drops the path (kept as the title
	   tooltip). */
	@media (max-height: 600px) {
		.project-page {
			min-height: 240px;
		}

		.project-head {
			flex-direction: row;
			flex-wrap: wrap;
			align-items: center;
			gap: 6px 8px;
			padding-bottom: 8px;
		}

		.ph-main {
			flex: 1 1 120px;
			flex-direction: row;
			align-items: center;
			gap: 4px;
		}

		.crumb {
			align-self: center;
			display: grid;
			place-items: center;
			flex-shrink: 0;
			width: 28px;
			height: 28px;
			margin-left: -6px;
			border-radius: 0;
		}

		.crumb:hover {
			background: var(--bg-hover);
		}

		.crumb span,
		.ph-meta {
			display: none;
		}

		.ph-title-row {
			gap: 8px;
		}

		.project-title {
			font-size: var(--fs-lg);
			line-height: 1.15;
		}

		.icon-link {
			width: 26px;
			height: 26px;
		}

		/* Pill and controls wrap as separate items, so when a model selector
		   doesn't fit, only the controls drop a row and the pill stays beside
		   the name. */
		.header-status {
			display: contents;
		}

		.controls {
			flex-wrap: wrap;
			justify-content: flex-end;
			margin-left: auto;
		}

		/* "Claude" reads as a provider on its own; the inset caption costs
		   ~60px of a row that has none to spare. The model caption stays —
		   a bare "Default" would be ambiguous. */
		.ctl-provider .ctl-label {
			display: none;
		}

		.provider-select {
			height: 30px;
		}

		.ctl-provider .provider-select {
			padding-left: 10px;
		}

		.command-bar {
			margin-top: 6px;
			padding: 4px;
		}
	}

	/* Schedules tab */
	.schedules-fill {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		padding: 2px 2px 8px;
	}

	.schedules-fill > h3 {
		margin: 4px 0 16px;
		font-family: var(--font-display);
		font-size: var(--fs-lg);
		font-weight: 400;
	}

	.schedules-header {
		display: flex;
		justify-content: flex-end;
		margin-bottom: 12px;
	}

	.schedule-list-compact {
		display: flex;
		flex-direction: column;
		gap: 8px;
	}

	.schedule-card {
		padding: 14px 16px;
		transition: border-color var(--dur-1) steps(2), opacity var(--dur-2) steps(2);
	}

	.schedule-card:hover {
		border-color: var(--border-strong);
	}

	.disabled-card {
		opacity: 0.55;
	}

	.sc-row {
		display: flex;
		align-items: center;
		gap: 10px;
		margin-bottom: 6px;
		flex-wrap: wrap;
	}

	.sc-name {
		font-weight: var(--fw-semibold);
		font-size: var(--fs-sm);
	}

	.sc-badge {
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		padding: 0 7px;
		line-height: 17px;
		border-radius: 0;
		background: var(--well);
		box-shadow: inset 0 0 0 2px #000;
		color: var(--text-secondary);
		text-transform: uppercase;
		letter-spacing: var(--tracking-caps);
	}

	.cron-badge {
		background: var(--info-soft);
		box-shadow: inset 0 0 0 2px #000;
		color: var(--info);
	}

	.sc-bundled {
		background: var(--queued-soft);
		box-shadow: inset 0 0 0 2px #000;
		color: var(--queued-text);
	}

	.sc-expr {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
	}

	.sc-actions {
		margin-left: auto;
		display: flex;
		gap: 4px;
	}

	.btn-danger-xs {
		color: var(--danger-text);
		border-color: var(--danger-line);
		background: transparent;
	}

	.btn-danger-xs:hover {
		color: var(--danger-hover);
		border-color: var(--danger);
		background: var(--danger-soft);
	}

	.sc-prompt {
		font-size: var(--fs-xs);
		line-height: 1.5;
		color: var(--text-secondary);
		margin-bottom: 6px;
	}

	.sc-meta {
		display: flex;
		flex-wrap: wrap;
		gap: 6px 14px;
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
	}

	.sc-tag {
		font-family: var(--font-sans);
		padding: 0 7px;
		line-height: 17px;
		border-radius: 0;
		background: var(--well);
		color: var(--text-secondary);
	}

	.modal-hdr {
		display: flex;
		justify-content: space-between;
		align-items: center;
		margin-bottom: 16px;
	}

	.modal-hdr h2 {
		font-family: var(--font-display);
		font-size: var(--fs-lg);
		font-weight: 400;
	}

	/* Issues tab */
	.issues-fill {
		flex: 1;
		min-height: 0;
		overflow: hidden;
		display: flex;
		flex-direction: column;
	}

	/* Wiki tab */
	.wiki-fill {
		flex: 1;
		min-height: 0;
		overflow: hidden;
		display: flex;
		flex-direction: column;
	}

	.wiki-layout {
		display: flex;
		flex: 1;
		min-height: 0;
		overflow: hidden;
	}

	.wiki-sidebar {
		width: 220px;
		flex-shrink: 0;
		border-right: 1px solid var(--border);
		display: flex;
		flex-direction: column;
		overflow-y: auto;
		transition: width 0.15s steps(2);
	}

	.wiki-layout.nav-collapsed .wiki-sidebar {
		width: 36px;
		overflow: hidden;
	}

	.wiki-sidebar-hdr {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 8px;
		padding: 8px 8px 8px 12px;
		border-bottom: 1px solid var(--border);
		flex-shrink: 0;
	}

	.wiki-layout.nav-collapsed .wiki-sidebar-hdr {
		justify-content: center;
		padding: 8px 0;
	}

	.wiki-sidebar-title {
		font-size: var(--fs-2xs);
		font-weight: 700;
		text-transform: uppercase;
		color: var(--text-secondary);
		letter-spacing: var(--tracking-caps);
	}

	.wiki-nav-toggle {
		display: flex;
		align-items: center;
		justify-content: center;
		width: 24px;
		height: 24px;
		padding: 0;
		background: none;
		border: none;
		border-radius: 0;
		color: var(--text-secondary);
		cursor: pointer;
		flex-shrink: 0;
	}

	.wiki-nav-toggle:hover {
		color: var(--text-primary);
		background: var(--bg-tertiary);
	}

	.wiki-sidebar-empty {
		padding: 10px 12px;
		font-size: var(--fs-xs);
	}

	.wiki-page-item {
		display: flex;
		align-items: center;
		gap: 6px;
		width: 100%;
		padding: 7px 12px;
		background: none;
		border: none;
		cursor: pointer;
		text-align: left;
		color: var(--text-primary);
		font-size: var(--fs-xs);
		transition: background 0.15s;
		border-left: 2px solid transparent;
	}

	.wiki-page-item:hover {
		background: var(--bg-tertiary);
	}

	.wiki-page-item.active {
		background: var(--accent-soft);
		border-left-color: var(--accent);
		color: var(--text-primary);
		font-weight: 600;
	}

	.wiki-page-slug {
		flex: 1;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.wiki-main {
		flex: 1;
		min-width: 0;
		overflow-y: auto;
		padding: 16px 20px;
	}

	.wiki-viewer-hdr {
		display: flex;
		justify-content: space-between;
		align-items: flex-start;
		margin-bottom: 16px;
		gap: 12px;
	}

	.wiki-page-title {
		font-family: var(--font-display);
		font-size: var(--fs-lg);
		font-weight: 400;
		line-height: 1.05;
		letter-spacing: 0;
		margin: 0;
	}

	.wiki-page-meta {
		display: flex;
		align-items: center;
		gap: 6px;
		margin-top: 4px;
	}

	.wiki-page-cat-badge {
		font-size: var(--fs-2xs);
		padding: 1px 6px;
		border-radius: 0;
		background: var(--bg-tertiary);
		color: var(--text-secondary);
		text-transform: uppercase;
		font-weight: 600;
	}

	.wiki-tag {
		font-size: var(--fs-2xs);
		padding: 1px 7px;
		border-radius: 0;
		background: var(--accent-soft);
		color: var(--accent);
	}

	.wiki-content-body {
		font-size: var(--fs-base);
		line-height: 1.7;
		min-width: 0;
	}

	/* MarkdownBody defaults are compact (task summaries). Wiki pages are documents. */
	.wiki-content-body :global(.markdown-body) {
		font-size: var(--fs-base);
		line-height: 1.7;
	}

	/* Heading sizes stay on Galmuri11's 12px grid (issue #636 §2-1): the old em
	   multipliers computed to 15.6px / 13.44px and blurred the pixel stems. */
	.wiki-content-body :global(.markdown-body h1) {
		font-size: var(--fs-lg);
		margin: 1.1em 0 0.45em;
		padding-bottom: 0.25em;
		border-bottom: 3px solid var(--border);
	}

	.wiki-content-body :global(.markdown-body h2) {
		font-size: var(--fs-lg);
		margin: 1em 0 0.4em;
	}

	.wiki-content-body :global(.markdown-body h3) {
		font-size: var(--fs-md);
		margin: 0.9em 0 0.3em;
	}

	.wiki-content-body :global(.markdown-body h4) {
		font-size: var(--fs-md);
		margin: 0.8em 0 0.25em;
	}

	.wiki-content-body :global(.markdown-body p) {
		margin: 0.55em 0;
	}

	.wiki-content-body :global(.markdown-body ul),
	.wiki-content-body :global(.markdown-body ol) {
		margin: 0.45em 0;
		padding-left: 1.4em;
	}

	.wiki-editor {
		display: flex;
		flex-direction: column;
		min-height: 0;
	}

	.wiki-editor-hdr {
		display: flex;
		align-items: center;
		gap: 10px;
		margin-bottom: 10px;
	}

	.wiki-title-input {
		flex: 1;
		font-size: var(--fs-md);
		font-weight: 600;
	}

	.wiki-editor-actions {
		display: flex;
		gap: 6px;
	}

	.btn-sm {
		padding: 4px 10px;
		font-size: var(--fs-xs);
	}

	.wiki-content-textarea {
		flex: 1;
		min-height: 300px;
		padding: 12px;
		font-family: var(--font-mono);
		font-size: var(--fs-sm);
		line-height: 1.6;
		border-radius: 0;
		border: 1px solid var(--border);
		background: var(--bg-secondary);
		color: var(--text-primary);
		resize: vertical;
	}

	@media (max-width: 768px) {
		.wiki-sidebar {
			width: 160px;
		}

		.wiki-layout.nav-collapsed .wiki-sidebar {
			width: 36px;
		}
	}
</style>
