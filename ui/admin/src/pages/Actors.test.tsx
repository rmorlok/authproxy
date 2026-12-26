// @vitest-environment jsdom
import * as React from 'react';
import {afterEach, beforeEach, describe, expect, it, vi} from 'vitest';
import {act, cleanup, render, waitFor} from '@testing-library/react';
import {configureStore} from '@reduxjs/toolkit';
import {Provider} from 'react-redux';
import {MemoryRouter} from 'react-router-dom';
import {listActors} from '@authproxy/api';

let mockPage = 1;
const mockSetPage = vi.fn((next: number) => {
    mockPage = next;
});
let lastPaginationChange: ((model: {page: number; pageSize: number}) => void) | undefined;

vi.mock('@mui/x-data-grid', () => ({
    DataGrid: (props: {onPaginationModelChange?: (model: {page: number; pageSize: number}) => void}) => {
        lastPaginationChange = props.onPaginationModelChange;
        return null;
    },
}));

vi.mock('nuqs', () => ({
    parseAsInteger: {withDefault: () => ({})},
    parseAsString: {withDefault: () => ({})},
    useQueryState: (key: string) =>
        key === 'page'
            ? [mockPage, mockSetPage]
            : [key === 'pageSize' ? 20 : '', vi.fn()],
}));

vi.mock('@authproxy/api', () => ({
    NAMESPACE_PATH_SEPARATOR: '.',
    ROOT_NAMESPACE_PATH: 'root',
    NamespaceState: {ACTIVE: 'active'},
    isStaleContinuationError: (err: unknown) =>
        typeof err === 'object' && err !== null && (err as {response?: {status?: number}}).response?.status === 410,
    listActors: vi.fn(),
    namespaceAndChildren: (path: string) => `${path}.**`,
    namespaces: {
        getByPath: vi.fn(),
        list: vi.fn(),
    },
}));

import Actors, {columns} from './Actors';

const initialNamespaceState = {
    currentPath: 'root',
    hasInitialized: true,
    current: null,
    status: 'succeeded',
    error: null,
    children: [],
    childrenHasMore: false,
    childrenStatus: 'succeeded',
    childrenError: null,
};

function renderActors() {
    const store = configureStore({
        reducer: {
            namespaces: (state = initialNamespaceState, action: {type: string; payload?: string}) =>
                action.type === 'test/selectNamespace'
                    ? {...state, currentPath: action.payload || 'root'}
                    : state,
        },
    });

    render(
        <Provider store={store}>
            <MemoryRouter>
                <Actors />
            </MemoryRouter>
        </Provider>,
    );

    return store;
}

describe('Actors table columns', () => {
    beforeEach(() => {
        mockPage = 1;
        mockSetPage.mockClear();
        lastPaginationChange = undefined;
        vi.mocked(listActors).mockResolvedValue({
            status: 200,
            data: {metadata: {}, items: []},
        } as any);
    });

    afterEach(() => {
        cleanup();
        vi.clearAllMocks();
    });

    it('shows current actor fields', () => {
        expect(columns.map(({field}) => field)).toEqual([
            'name',
            'id',
            'externalId',
            'namespace',
            'labels',
            'createdAt',
            'updatedAt',
        ]);
    });

    it('refetches actors for the selected namespace and its descendants', async () => {
        const store = renderActors();

        await waitFor(() => {
            expect(listActors).toHaveBeenCalledWith(expect.objectContaining({namespace: 'root.**'}));
        });

        act(() => {
            store.dispatch({type: 'test/selectNamespace', payload: 'root.platform'});
        });

        await waitFor(() => {
            expect(listActors).toHaveBeenLastCalledWith(expect.objectContaining({
                namespace: 'root.platform.**',
            }));
        });
    });

    // When a continuation token expires with HTTP 410 Gone, the table should clear
    // its cached pages, reset back to page 1, and fetch a fresh first page.
    it('restarts from page 1 when a continuation token returns HTTP 410', async () => {
        vi.mocked(listActors)
            .mockResolvedValueOnce({
                status: 200,
                data: {metadata: {continue: 'tok-stale'}, items: []},
            } as any)
            .mockRejectedValueOnce({
                response: {status: 410},
                message: 'Request failed with status code 410',
            })
            .mockResolvedValueOnce({
                status: 200,
                data: {metadata: {}, items: []},
            } as any);

        const store = configureStore({
            reducer: {
                namespaces: (state = initialNamespaceState) => state,
            },
        });

        const {rerender} = render(
            <Provider store={store}>
                <MemoryRouter>
                    <Actors />
                </MemoryRouter>
            </Provider>,
        );

        // Wait for initial page 1 load to capture the continuation token.
        await waitFor(() => {
            expect(listActors).toHaveBeenCalledTimes(1);
        });

        // Advance to page 2, which sends the continuation token and hits HTTP 410.
        act(() => {
            lastPaginationChange?.({page: 1, pageSize: 20});
        });
        rerender(
            <Provider store={store}>
                <MemoryRouter>
                    <Actors />
                </MemoryRouter>
            </Provider>,
        );

        // Verify page 2 used `continue`, then restarted cleanly from page 1 without `continue`.
        await waitFor(() => {
            expect(listActors).toHaveBeenCalledTimes(3);
        });
        expect(listActors).toHaveBeenNthCalledWith(2, {continue: 'tok-stale'});
        expect(listActors).toHaveBeenNthCalledWith(3, expect.objectContaining({
            namespace: 'root.**',
            limit: 20,
        }));
        expect(mockSetPage).toHaveBeenLastCalledWith(1);
    });
});
