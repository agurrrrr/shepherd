/**
 * Per-conversation live output buffers (#21).
 *
 * The project page keeps one buffer per thread so parallel tasks on different
 * conversations never interleave in one window. The store is a plain object
 * keyed by thread id; every function mutates the entry in place and the page
 * re-assigns the store (`buffers = { ...buffers }`) for reactivity.
 *
 * Entry shape:
 *   { lines: string[], open: boolean, unread: number,
 *     runningTaskId: number|null, runningSheep: string }
 *
 * `open` tracks the appendLiveOutput state contract (last line incomplete).
 * `unread` counts output events that arrived while the thread was not the
 * active tab; the tab badge shows it and opening the tab clears it.
 *
 * Events for a thread id the store has never seen (a closed or unknown
 * conversation) still get an entry — the buffers are lazy and the UI only
 * renders threads it knows about, so nothing crashes on stray ids.
 */
import { appendLiveOutput } from './liveOutput.js';

export const MAX_THREAD_LINES = 5000;

/** @returns {Record<number, {lines: string[], open: boolean, unread: number, runningTaskId: number|null, runningSheep: string}>} */
export function newThreadBuffers() {
	return {};
}

function entryFor(buffers, threadId) {
	if (!threadId) return null;
	if (!buffers[threadId]) {
		buffers[threadId] = { lines: [], open: false, unread: 0, runningTaskId: null, runningSheep: '' };
	}
	return buffers[threadId];
}

/**
 * @param {Record<number, any>} buffers
 * @param {number} threadId
 * @returns {{lines: string[], open: boolean, unread: number, runningTaskId: number|null, runningSheep: string}|null}
 */
export function threadEntry(buffers, threadId) {
	return buffers?.[threadId] || null;
}

/**
 * Append one SSE output payload to a thread's buffer.
 * @param {Record<number, any>} buffers
 * @param {number} threadId
 * @param {string} text coalesced chunk from the server
 * @param {boolean} isActive true when this thread is the active tab
 * @returns {boolean} false when nothing was appended
 */
export function appendThreadOutput(buffers, threadId, text, isActive = false) {
	if (!threadId || text == null || text === '') return false;
	const entry = entryFor(buffers, threadId);
	const state = { open: entry.open };
	entry.lines = appendLiveOutput(entry.lines, text, state, MAX_THREAD_LINES);
	entry.open = state.open;
	if (!isActive) entry.unread += 1;
	return true;
}

/**
 * A task started on a thread: restart that thread's buffer only, and record
 * who is running it. Other threads keep their buffers untouched.
 * @param {Record<number, any>} buffers
 * @param {{thread_id?: number, task_id?: number, sheep_name?: string, prompt?: string}} data
 * @returns {boolean}
 */
export function startThreadTask(buffers, data) {
	const threadId = data?.thread_id;
	if (!threadId) return false;
	const entry = entryFor(buffers, threadId);
	entry.lines = [`▶ ${data?.prompt ?? ''}`, ''];
	entry.open = false;
	entry.runningTaskId = data?.task_id ?? null;
	entry.runningSheep = data?.sheep_name ?? '';
	entry.unread = 0;
	return true;
}

/**
 * A task on the thread ended (complete/fail/stop): clear the running record.
 * A task_id that belongs to another task leaves the entry alone.
 * @param {Record<number, any>} buffers
 * @param {{thread_id?: number, task_id?: number}} data
 * @returns {boolean}
 */
export function finishThreadTask(buffers, data) {
	const threadId = data?.thread_id;
	const entry = threadId ? buffers[threadId] : null;
	if (!entry) return false;
	if (data?.task_id && entry.runningTaskId && entry.runningTaskId !== data.task_id) return false;
	entry.runningTaskId = null;
	entry.runningSheep = '';
	return true;
}

/**
 * Record the running task/sheep from the authoritative thread list.
 * @param {Record<number, any>} buffers
 * @param {number} threadId
 * @param {number|null} taskId
 * @param {string} sheepName
 */
export function setThreadRunning(buffers, threadId, taskId, sheepName) {
	const entry = entryFor(buffers, threadId);
	entry.runningTaskId = taskId ?? null;
	entry.runningSheep = sheepName ?? '';
}

/**
 * Replace a thread's buffer with stored output (GET /api/tasks/:id).
 * Stored lines are complete entries, so the buffer is not left open.
 * @param {Record<number, any>} buffers
 * @param {number} threadId
 * @param {string[]} lines
 */
export function setThreadLines(buffers, threadId, lines) {
	const entry = entryFor(buffers, threadId);
	entry.lines = Array.isArray(lines) ? lines : [];
	entry.open = false;
}

/** Clear the unread mark when the tab becomes active. */
export function markThreadRead(buffers, threadId) {
	const entry = buffers?.[threadId];
	if (entry) entry.unread = 0;
}