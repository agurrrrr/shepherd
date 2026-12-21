/**
 * Unit tests for per-thread live output buffers (#21).
 * Run: node --test src/lib/threadBuffers.test.js
 */
import { describe, it } from 'node:test';
import assert from 'node:assert/strict';
import {
	newThreadBuffers,
	threadEntry,
	appendThreadOutput,
	startThreadTask,
	finishThreadTask,
	setThreadRunning,
	setThreadLines,
	markThreadRead,
	MAX_THREAD_LINES,
} from './threadBuffers.js';

describe('appendThreadOutput', () => {
	it('keeps two threads\' lines separate', () => {
		const buffers = newThreadBuffers();
		appendThreadOutput(buffers, 1, 'alpha-1\n', true);
		appendThreadOutput(buffers, 2, 'beta-1\n', false);
		appendThreadOutput(buffers, 1, 'alpha-2\n', true);
		assert.deepEqual(threadEntry(buffers, 1).lines, ['alpha-1', 'alpha-2']);
		assert.deepEqual(threadEntry(buffers, 2).lines, ['beta-1']);
	});

	it('counts unread only for background threads', () => {
		const buffers = newThreadBuffers();
		appendThreadOutput(buffers, 1, 'a\n', true);
		appendThreadOutput(buffers, 2, 'b\n', false);
		appendThreadOutput(buffers, 2, 'c\n', false);
		assert.equal(threadEntry(buffers, 1).unread, 0);
		assert.equal(threadEntry(buffers, 2).unread, 2);
		markThreadRead(buffers, 2);
		assert.equal(threadEntry(buffers, 2).unread, 0);
	});

	it('tracks the open-chunk state per thread', () => {
		const buffers = newThreadBuffers();
		appendThreadOutput(buffers, 1, 'partial', false);
		assert.equal(threadEntry(buffers, 1).open, true);
		appendThreadOutput(buffers, 1, ' complete\n', false);
		assert.equal(threadEntry(buffers, 1).open, false);
		// The server coalescer owns line boundaries; chunks are never merged here.
		assert.deepEqual(threadEntry(buffers, 1).lines, ['partial', ' complete']);
	});

	it('caps lines at MAX_THREAD_LINES', () => {
		const buffers = newThreadBuffers();
		const many = Array.from({ length: MAX_THREAD_LINES + 100 }, (_, i) => `line${i}\n`).join('');
		appendThreadOutput(buffers, 1, many, true);
		const lines = threadEntry(buffers, 1).lines;
		assert.equal(lines.length, MAX_THREAD_LINES);
		assert.equal(lines[0], `line${100}`);
		assert.equal(lines[MAX_THREAD_LINES - 1], `line${MAX_THREAD_LINES + 99}`);
	});

	it('ignores empty text and missing thread ids', () => {
		const buffers = newThreadBuffers();
		assert.equal(appendThreadOutput(buffers, 1, '', true), false);
		assert.equal(appendThreadOutput(buffers, 0, 'x\n', true), false);
		assert.equal(appendThreadOutput(buffers, null, 'x\n', true), false);
		assert.deepEqual(buffers, {});
	});

	it('handles an unknown thread id without crashing', () => {
		const buffers = newThreadBuffers();
		assert.equal(appendThreadOutput(buffers, 999, 'stray\n', false), true);
		assert.deepEqual(threadEntry(buffers, 999).lines, ['stray']);
	});
});

describe('startThreadTask', () => {
	it('restarts only the started thread\'s buffer', () => {
		const buffers = newThreadBuffers();
		appendThreadOutput(buffers, 1, 'old alpha\n', true);
		appendThreadOutput(buffers, 2, 'old beta\n', true);
		startThreadTask(buffers, { thread_id: 2, task_id: 22, sheep_name: '양동이', prompt: 'do beta' });
		assert.deepEqual(threadEntry(buffers, 1).lines, ['old alpha']);
		assert.equal(threadEntry(buffers, 1).runningTaskId, null);
		assert.deepEqual(threadEntry(buffers, 2).lines, ['▶ do beta', '']);
		assert.equal(threadEntry(buffers, 2).runningTaskId, 22);
		assert.equal(threadEntry(buffers, 2).runningSheep, '양동이');
	});

	it('clears the unread mark of the started thread', () => {
		const buffers = newThreadBuffers();
		appendThreadOutput(buffers, 3, 'x\n', false);
		startThreadTask(buffers, { thread_id: 3, task_id: 31, prompt: 'p' });
		assert.equal(threadEntry(buffers, 3).unread, 0);
	});

	it('ignores events without a thread id', () => {
		const buffers = newThreadBuffers();
		assert.equal(startThreadTask(buffers, { task_id: 5, prompt: 'p' }), false);
		assert.deepEqual(buffers, {});
	});
});

describe('finishThreadTask', () => {
	it('clears the running record of the finished thread only', () => {
		const buffers = newThreadBuffers();
		startThreadTask(buffers, { thread_id: 1, task_id: 11, sheep_name: 'a', prompt: 'p' });
		startThreadTask(buffers, { thread_id: 2, task_id: 21, sheep_name: 'b', prompt: 'p' });
		assert.equal(finishThreadTask(buffers, { thread_id: 1, task_id: 11 }), true);
		assert.equal(threadEntry(buffers, 1).runningTaskId, null);
		assert.equal(threadEntry(buffers, 1).runningSheep, '');
		assert.equal(threadEntry(buffers, 2).runningTaskId, 21);
	});

	it('leaves the entry when the task id belongs to another task', () => {
		const buffers = newThreadBuffers();
		startThreadTask(buffers, { thread_id: 1, task_id: 11, sheep_name: 'a', prompt: 'p' });
		assert.equal(finishThreadTask(buffers, { thread_id: 1, task_id: 12 }), false);
		assert.equal(threadEntry(buffers, 1).runningTaskId, 11);
	});

	it('returns false for unknown threads', () => {
		const buffers = newThreadBuffers();
		assert.equal(finishThreadTask(buffers, { thread_id: 77, task_id: 1 }), false);
	});
});

describe('setThreadRunning / setThreadLines', () => {
	it('records the running task from the thread list', () => {
		const buffers = newThreadBuffers();
		setThreadRunning(buffers, 4, 44, '양');
		assert.equal(threadEntry(buffers, 4).runningTaskId, 44);
		assert.equal(threadEntry(buffers, 4).runningSheep, '양');
		setThreadRunning(buffers, 4, null, '');
		assert.equal(threadEntry(buffers, 4).runningTaskId, null);
	});

	it('replaces stored output and closes the open state', () => {
		const buffers = newThreadBuffers();
		appendThreadOutput(buffers, 5, 'half', false);
		setThreadLines(buffers, 5, ['saved line']);
		assert.deepEqual(threadEntry(buffers, 5).lines, ['saved line']);
		assert.equal(threadEntry(buffers, 5).open, false);
		setThreadLines(buffers, 5, null);
		assert.deepEqual(threadEntry(buffers, 5).lines, []);
	});
});