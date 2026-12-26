import {beforeEach, describe, expect, it, vi} from 'vitest';
import {combineReducers, configureStore} from '@reduxjs/toolkit';
import {API_VERSION, connections, connectors} from '@authproxy/api';
import connectionsReducer, {fetchConnectionsAsync} from '../store/connectionsSlice';
import connectorsReducer, {fetchConnectorsAsync} from '../store/connectorsSlice';
import {connectionFixture, connectorFixture} from '../testing/resources';

vi.mock('@authproxy/api', async () => {
    const actual = await vi.importActual<typeof import('@authproxy/api')>('@authproxy/api');
    return {
        ...actual,
        connections: {
            ...actual.connections,
            list: vi.fn(),
        },
        connectors: {
            ...actual.connectors,
            list: vi.fn(),
        },
    };
});

function createTestStore() {
    return configureStore({
        reducer: combineReducers({
            connections: connectionsReducer,
            connectors: connectorsReducer,
        }),
    });
}

describe('marketplace list continuation handling', () => {
    beforeEach(() => {
        vi.mocked(connections.list).mockReset();
        vi.mocked(connectors.list).mockReset();
    });

    // Multi-page connection fetches should pass the opaque continuation token
    // and restart cleanly from page 1 once when a token returns HTTP 410 Gone.
    it('restarts fetchConnectionsAsync from page 1 on HTTP 410 stale continuation', async () => {
        const connector = connectorFixture({displayName: 'GitHub'});
        const staleFirst = connectionFixture({id: 'cxn_stale_1', connector});
        const freshFirst = connectionFixture({id: 'cxn_fresh_1', connector});
        const freshSecond = connectionFixture({id: 'cxn_fresh_2', connector});

        vi.mocked(connections.list)
            // First attempt returns page 1 with a continuation token that later goes stale.
            .mockResolvedValueOnce({
                status: 200,
                data: {apiVersion: API_VERSION, kind: 'ConnectionList', metadata: {continue: 'tok-stale'}, items: [staleFirst]},
            } as any)
            // Page 2 rejects with HTTP 410 Gone, triggering a restart from page 1.
            .mockRejectedValueOnce({response: {status: 410}})
            // Restarted attempt loads page 1 and page 2 cleanly.
            .mockResolvedValueOnce({
                status: 200,
                data: {apiVersion: API_VERSION, kind: 'ConnectionList', metadata: {continue: 'tok-fresh'}, items: [freshFirst]},
            } as any)
            .mockResolvedValueOnce({
                status: 200,
                data: {apiVersion: API_VERSION, kind: 'ConnectionList', metadata: {}, items: [freshSecond]},
            } as any);

        const store = createTestStore();
        await store.dispatch(fetchConnectionsAsync());

        expect(connections.list).toHaveBeenNthCalledWith(1, {limit: 100});
        expect(connections.list).toHaveBeenNthCalledWith(2, {continue: 'tok-stale'});
        expect(connections.list).toHaveBeenNthCalledWith(3, {limit: 100});
        expect(connections.list).toHaveBeenNthCalledWith(4, {continue: 'tok-fresh'});
        expect(store.getState().connections.status).toBe('succeeded');
        expect(store.getState().connections.items.map((c) => c.metadata.id)).toEqual(['cxn_fresh_1', 'cxn_fresh_2']);
    });

    // Multi-page connector fetches should also restart cleanly from page 1 on HTTP 410 Gone.
    it('restarts fetchConnectorsAsync from page 1 on HTTP 410 stale continuation', async () => {
        const staleFirst = connectorFixture({id: 'cxr_stale_1', displayName: 'Stale'});
        const freshFirst = connectorFixture({id: 'cxr_fresh_1', displayName: 'Fresh 1'});
        const freshSecond = connectorFixture({id: 'cxr_fresh_2', displayName: 'Fresh 2'});

        vi.mocked(connectors.list)
            .mockResolvedValueOnce({
                status: 200,
                data: {apiVersion: API_VERSION, kind: 'ConnectorList', metadata: {continue: 'tok-stale'}, items: [staleFirst]},
            } as any)
            .mockRejectedValueOnce({response: {status: 410}})
            .mockResolvedValueOnce({
                status: 200,
                data: {apiVersion: API_VERSION, kind: 'ConnectorList', metadata: {continue: 'tok-fresh'}, items: [freshFirst]},
            } as any)
            .mockResolvedValueOnce({
                status: 200,
                data: {apiVersion: API_VERSION, kind: 'ConnectorList', metadata: {}, items: [freshSecond]},
            } as any);

        const store = createTestStore();
        await store.dispatch(fetchConnectorsAsync());

        expect(connectors.list).toHaveBeenNthCalledWith(1, {limit: 100});
        expect(connectors.list).toHaveBeenNthCalledWith(2, {continue: 'tok-stale'});
        expect(connectors.list).toHaveBeenNthCalledWith(3, {limit: 100});
        expect(connectors.list).toHaveBeenNthCalledWith(4, {continue: 'tok-fresh'});
        expect(store.getState().connectors.status).toBe('succeeded');
        expect(store.getState().connectors.items.map((c) => c.metadata.id)).toEqual(['cxr_fresh_1', 'cxr_fresh_2']);
    });
});
