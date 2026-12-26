/**
 * Options of a model select, with the saved model kept among them. The list of a
 * CLI changes over time and can drop a model that is still saved; without an
 * option of its own the select would show blank.
 * @param {Array<{id: string, label: string}>} options
 * @param {string} current saved model id, '' for none
 */
export function optionsWithCurrent(options, current) {
	if (!current || options.some((o) => o.id === current)) return options;
	return [...options, { id: current, label: current + ' (not in config)' }];
}
