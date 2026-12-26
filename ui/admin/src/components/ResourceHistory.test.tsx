// @vitest-environment jsdom
import * as React from 'react';
import {afterEach, beforeEach, describe, expect, it, vi} from 'vitest';
import {cleanup, render, screen, waitFor, within} from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import {MemoryRouter} from 'react-router-dom';
import ResourceHistory from './ResourceHistory';
import {resourceEvents} from '@authproxy/api';

vi.mock('@authproxy/api', () => ({resourceEvents: {list: vi.fn()}}));

const list = vi.mocked(resourceEvents.list);

/** Builds one event. Without an actor it is a background change. */
function event(sequence: number, changes: string[], actorId?: string) {
  return {
    metadata: {sequence: String(sequence), occurredAt: '2026-12-26T15:00:00Z', publishedAt: '2026-12-26T15:00:01Z'},
    resource: {kind: 'Connection', id: 'cxn_1'},
    changes,
    ...(actorId ? {actor: {kind: 'Actor', id: actorId}} : {}),
  };
}

/** Builds a response page that resumes at token. */
function page(items: unknown[], token: string, metadata: {caughtUp?: boolean, permitted?: boolean} = {}) {
  return {status: 200, data: {items, metadata: {continue: token, head: '100', caughtUp: false, permitted: true, ...metadata}}} as any;
}

function renderHistory(id = 'cxn_1') {
  const element = (value: string) => (
    <MemoryRouter><ResourceHistory kind="Connection" id={value} namespace="root.acme"/></MemoryRouter>
  );
  const view = render(element(id));
  return {...view, showResource: (value: string) => view.rerender(element(value))};
}

describe('ResourceHistory', () => {
  beforeEach(() => list.mockReset());
  afterEach(cleanup);

  it('shows changes newest first with who made them', async () => {
    list.mockResolvedValueOnce(page([event(9, ['labels', 'spec'], 'act_1'), event(4, ['created'])], 't1', {caughtUp: true}));
    renderHistory();

    // Each row names its aspects, and a background change has no actor.
    const rows = within(await screen.findByRole('table', {name: 'Changes'})).getAllByRole('row').slice(1);
    expect(rows).toHaveLength(2);
    expect(within(rows[0]).getByText('labels')).toBeTruthy();
    expect(within(rows[0]).getByText('spec')).toBeTruthy();
    expect(within(rows[0]).getByRole('link', {name: 'act_1'}).getAttribute('href')).toBe('/actors/act_1');
    expect(within(rows[1]).getByText('created')).toBeTruthy();
    expect(within(rows[1]).getByText('Background change')).toBeTruthy();

    // Only this resource's events were requested, and there is nothing older.
    expect(list.mock.calls[0][0]).toEqual({before: 'latest', kind: ['Connection'], resourceId: ['cxn_1'], namespace: 'root.acme', limit: 20});
    expect(screen.queryByRole('button', {name: 'Show older changes'})).toBeNull();
  });

  it('pages back through older changes', async () => {
    const user = userEvent.setup();
    const newest = Array.from({length: 20}, (_, i) => event(100 - i, ['state'], 'act_1'));
    list.mockResolvedValueOnce(page(newest, 't1'));
    list.mockResolvedValueOnce(page([event(5, ['created'])], 't2', {caughtUp: true}));
    renderHistory();

    // Older changes are added below the first page, using only its token.
    await user.click(await screen.findByRole('button', {name: 'Show older changes'}));
    expect(await screen.findByText('created')).toBeTruthy();
    expect(screen.getAllByText('state')).toHaveLength(20);
    expect(list.mock.calls[1][0]).toEqual({continue: 't1', limit: 20});
    expect(screen.queryByRole('button', {name: 'Show older changes'})).toBeNull();
  });

  it('reads past empty pages, and stops after a limited number', async () => {
    const user = userEvent.setup();
    list.mockImplementation(async () => page([], `t${list.mock.calls.length}`));
    renderHistory();

    // The history is unfinished, so it isn't reported as empty.
    const keepLooking = await screen.findByRole('button', {name: 'Keep looking'});
    expect(list).toHaveBeenCalledTimes(10);
    expect(screen.getByText('No changes found yet.')).toBeTruthy();

    // Continuing picks up from the last empty page.
    list.mockResolvedValueOnce(page([event(1, ['created'])], 'end', {caughtUp: true}));
    await user.click(keepLooking);
    expect(await screen.findByText('created')).toBeTruthy();
    expect(list.mock.calls[10][0]).toEqual({continue: 't10', limit: 20});
  });

  it('says when a resource has no retained changes', async () => {
    list.mockResolvedValueOnce(page([], 't1', {caughtUp: true}));
    renderHistory();
    expect(await screen.findByText('No recent changes.')).toBeTruthy();
  });

  it.each([
    ['no permission for this resource', () => list.mockResolvedValueOnce(page([], 't1', {permitted: false}))],
    ['no event permission at all', () => list.mockRejectedValueOnce(Object.assign(new Error('forbidden'), {response: {status: 403}}))],
  ])('stays hidden with %s', async (_name, answer) => {
    answer();
    const {container} = renderHistory();
    await waitFor(() => expect(list).toHaveBeenCalledTimes(1));

    // Let the answer be handled, then check that nothing was or is shown.
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(container.textContent).toBe('');
  });

  it('shows a failure and can try again', async () => {
    const user = userEvent.setup();
    list.mockRejectedValueOnce(Object.assign(new Error('failed'), {response: {status: 500, data: {error: 'database unavailable'}}}));
    renderHistory();
    expect(await screen.findByText('database unavailable')).toBeTruthy();

    list.mockResolvedValueOnce(page([event(1, ['created'])], 't1', {caughtUp: true}));
    await user.click(screen.getByRole('button', {name: 'Try again'}));
    expect(await screen.findByText('created')).toBeTruthy();
    expect(screen.queryByText('database unavailable')).toBeNull();
  });

  it('refreshes from the newest change', async () => {
    const user = userEvent.setup();
    list.mockResolvedValueOnce(page([event(1, ['created'])], 't1', {caughtUp: true}));
    renderHistory();
    await screen.findByText('created');

    // The list is replaced rather than added to.
    list.mockResolvedValueOnce(page([event(2, ['labels']), event(1, ['created'])], 't2', {caughtUp: true}));
    await user.click(screen.getByRole('button', {name: 'Refresh history'}));
    expect(await screen.findByText('labels')).toBeTruthy();
    expect(screen.getAllByText('created')).toHaveLength(1);
    expect(list.mock.calls[1][0]).toMatchObject({before: 'latest'});
  });

  it('ignores a late answer for the previous resource', async () => {
    let answerFirst: (value: any) => void = () => {};
    list.mockReturnValueOnce(new Promise((resolve) => { answerFirst = resolve; }) as any);
    list.mockResolvedValueOnce(page([event(2, ['labels'])], 't2', {caughtUp: true}));
    const {showResource} = renderHistory('cxn_1');

    // The page moves to another resource before the first one's answer arrives.
    showResource('cxn_2');
    await screen.findByText('labels');
    answerFirst(page([event(1, ['deleted'])], 't1', {caughtUp: true}));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(screen.queryByText('deleted')).toBeNull();
    expect(screen.getByText('labels')).toBeTruthy();
  });
});
