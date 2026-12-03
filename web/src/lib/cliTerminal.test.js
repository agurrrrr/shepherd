// Node built-in runner: node --test web/src/lib/cliTerminal.test.js
// The samples are real output of the CLIs, with shortened tokens.
import { describe, it } from 'node:test';
import assert from 'node:assert/strict';
import { findLogin, decodeBase64 } from './cliTerminal.js';

describe('findLogin', () => {
	it('reads the hyperlink of claude', () => {
		const raw =
			"Opening browser to sign in…\r\nIf the browser didn't open, visit:\r\n\x1b]8;;https://claude.ai/oauth/authorize?z-XA\x07\x1b[94mhttps://claude.ai/oauth/authorize?z-XA\x1b[39m\x1b]8;;\x07\r\nPaste code here if prompted > ";
		assert.deepEqual(findLogin(raw), { url: 'https://claude.ai/oauth/authorize?z-XA', code: '' });
	});

	it('reads the link and code of codex', () => {
		const raw =
			'1. Open this link\r\n   \x1b[94mhttps://auth.openai.com/codex/device\x1b[0m\r\n2. Enter this one-time code \x1b[90m(expires in 15 minutes)\x1b[0m\r\n   \x1b[94mGW5T-YHZ3E\x1b[0m\r\n';
		assert.deepEqual(findLogin(raw), { url: 'https://auth.openai.com/codex/device', code: 'GW5T-YHZ3E' });
	});

	it('reads the link and code of grok', () => {
		const raw = '  https://accounts.x.ai/oauth2/device?user_code=AQ4J-N3J4\r\n\r\nConfirm this code:\r\n\r\n  AQ4J-N3J4\r\n';
		assert.deepEqual(findLogin(raw), { url: 'https://accounts.x.ai/oauth2/device?user_code=AQ4J-N3J4', code: 'AQ4J-N3J4' });
	});

	it('joins a link that agy breaks over lines', () => {
		const full = 'https://accounts.google.com/o/oauth2/auth?a=1&state=ABCD-EFGH';
		const raw = `\x1b]8;id=x;${full}\x07https://accounts.goo\x1b[m\x1b]8;;\x07\r\n \x1b]8;id=x;${full}\x07gle.com/o/oauth2\x1b]8;;\x07`;
		assert.deepEqual(findLogin(raw), { url: full, code: '' });
	});

	it('ignores help pages and unsafe links', () => {
		assert.deepEqual(findLogin('see https://opencode.ai/docs or http://evil/login'), { url: '', code: '' });
		assert.equal(findLogin('\x1b]8;;javascript:login()\x07x\x1b]8;;\x07').url, '');
	});
});

it('decodes base64 bytes', () => {
	assert.deepEqual([...decodeBase64('4pSM')], [0xe2, 0x94, 0x8c]);
	assert.equal(decodeBase64(null).length, 0);
});
