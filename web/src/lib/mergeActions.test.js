/**
 * Unit tests for the merge-state decisions (#22).
 * Run: node --test src/lib/mergeActions.test.js
 */
import { describe, it } from 'node:test';
import assert from 'node:assert/strict';
import { conflictFiles, mergeActionsFor, unmergedThreads, parallelismOptions } from './mergeActions.js';

describe('conflictFiles', () => {
	it('splits newline-separated paths and trims them', () => {
		assert.deepEqual(conflictFiles('src/a.go\n src/b.go\n\tREADME.md'), ['src/a.go', 'src/b.go', 'README.md']);
	});

	it('drops empty lines and tolerates a missing detail', () => {
		assert.deepEqual(conflictFiles('\n\na\n\n'), ['a']);
		assert.deepEqual(conflictFiles(''), []);
		assert.deepEqual(conflictFiles(null), []);
		assert.deepEqual(conflictFiles(undefined), []);
	});
});

describe('mergeActionsFor', () => {
	it('offers merge and discard for pending', () => {
		assert.deepEqual(mergeActionsFor('pending'), ['merge', 'discard']);
	});

	it('offers resolve, merge and discard for conflict', () => {
		assert.deepEqual(mergeActionsFor('conflict'), ['resolve', 'merge', 'discard']);
	});

	it('offers nothing for merged, none or unknown states', () => {
		assert.deepEqual(mergeActionsFor('merged'), []);
		assert.deepEqual(mergeActionsFor('none'), []);
		assert.deepEqual(mergeActionsFor(undefined), []);
	});
});

describe('unmergedThreads', () => {
	it('keeps pending and conflict threads, matching the server check', () => {
		const threads = [
			{ id: 1, merge_state: 'merged', status: 'open' },
			{ id: 2, merge_state: 'pending', status: 'open' },
			{ id: 3, merge_state: 'conflict', status: 'open' },
			{ id: 4, merge_state: 'none', status: 'open' },
			{ id: 5, merge_state: 'pending', status: 'closed' },
		];
		assert.deepEqual(unmergedThreads(threads).map((t) => t.id), [2, 3, 5]);
	});

	it('returns an empty list for a missing list', () => {
		assert.deepEqual(unmergedThreads(null), []);
		assert.deepEqual(unmergedThreads(undefined), []);
	});
});

describe('parallelismOptions', () => {
	it('lists 1..max', () => {
		assert.deepEqual(parallelismOptions(3), [1, 2, 3]);
	});

	it('falls back to just 1 for a missing or bad max', () => {
		assert.deepEqual(parallelismOptions(null), [1]);
		assert.deepEqual(parallelismOptions(0), [1]);
		assert.deepEqual(parallelismOptions('bad'), [1]);
	});
});