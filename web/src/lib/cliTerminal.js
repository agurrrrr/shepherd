// Helpers for the CLI login panel (CliSetup.svelte): find the login link and
// the one-time code in raw terminal output.

const OSC8 = /\x1b\]8;[^;\x07\x1b]*;([^\x07\x1b]*)(?:\x07|\x1b\\)([\s\S]*?)\x1b\]8;;(?:\x07|\x1b\\)/g;
const OSC = /\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g;
const CSI = /\x1b\[[0-?]*[ -/]*[@-~]/g;
const PLAIN_URL = /https?:\/\/[^\s"'<>\x00-\x1f\x7f│]+/g;
// Links that a login can use. The output also has links to help pages.
const LOGIN_URL = /oauth|authorize|device|login|signin|auth/i;
const CODE = /\b[A-Z0-9]{4}-[A-Z0-9]{4,5}\b/g;

/**
 * @param {string} raw terminal output with escape sequences
 * @returns {{ url: string, code: string }} empty strings when nothing was found
 */
export function findLogin(raw) {
	/** @type {string[]} */
	const urls = [];
	// A hyperlink holds the full address even when the CLI breaks the visible
	// text into lines, so it wins and its text is removed.
	let text = raw.replace(OSC8, (_, url) => {
		urls.push(url);
		return ' ';
	});
	text = text.replace(OSC, '').replace(CSI, '');
	for (const m of text.matchAll(PLAIN_URL)) urls.push(m[0].replace(/[.,)\]]+$/, ''));
	const logins = urls.filter((u) => u.startsWith('https://') && LOGIN_URL.test(u));
	const codes = text.replace(PLAIN_URL, ' ').match(CODE) || [];
	return { url: logins[logins.length - 1] || '', code: codes[codes.length - 1] || '' };
}

/** @param {string} b64 */
export function decodeBase64(b64) {
	if (!b64) return new Uint8Array(0);
	return Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
}
