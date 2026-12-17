// @vitest-environment jsdom
import React, { forwardRef, useEffect, useImperativeHandle } from 'react';
import { describe, expect, it, vi, afterEach } from 'vitest';
import {
	render,
	screen,
	fireEvent,
	waitFor,
	cleanup,
} from '@testing-library/react';
import UpdateEmailTemplateModal from './UpdateEmailTemplateModal';
import { UpdateModalViews } from '../constants';

afterEach(cleanup);

const mutation = vi.fn(() => ({
	toPromise: () =>
		Promise.resolve({ data: { _add_email_template: { message: 'saved' } } }),
}));
vi.mock('urql', () => ({ useClient: () => ({ mutation }) }));
vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

// Stands in for Unlayer's editor, which answers exportHtml asynchronously
// through its iframe and never answers once it has been unmounted.
vi.mock('react-email-editor', () => ({
	default: forwardRef(function FakeEmailEditor(_props, ref) {
		const state = { mounted: true };
		useEffect(
			() => () => {
				state.mounted = false;
			},
			[],
		);
		useImperativeHandle(ref, () => ({
			editor: {
				exportHtml: (cb: (d: { html: string; design: object }) => void) =>
					setTimeout(() => {
						if (state.mounted)
							cb({ html: '<p>unlayer</p>', design: { body: {} } });
					}, 10),
				loadDesign: () => {},
			},
		}));
		return <div>unlayer editor</div>;
	}),
}));

describe('UpdateEmailTemplateModal', () => {
	it('saves a template made in the Unlayer editor', async () => {
		render(
			<UpdateEmailTemplateModal
				view={UpdateModalViews.ADD}
				fetchEmailTemplatesData={() => {}}
			/>,
		);
		fireEvent.click(screen.getByText('Add Template'));
		fireEvent.change(screen.getByPlaceholderText('Subject Line'), {
			target: { value: 'Welcome' },
		});
		fireEvent.click(screen.getByLabelText('Unlayer Editor'));
		fireEvent.click(screen.getByRole('button', { name: 'Save' }));

		// The drawer used to close as soon as Save was clicked, unmounting the
		// editor before its export answered, so nothing was ever sent.
		await waitFor(() => expect(mutation).toHaveBeenCalledTimes(1));
		const [, vars] = mutation.mock.calls[0] as unknown as [
			unknown,
			{ params: { template: string; design: string; subject: string } },
		];
		expect(vars.params.subject).toBe('Welcome');
		expect(vars.params.template).toBe('<p>unlayer</p>');
		expect(JSON.parse(vars.params.design)).toEqual({ body: {} });
		await waitFor(() =>
			expect(screen.queryByText('unlayer editor')).toBeNull(),
		);
	});
});
