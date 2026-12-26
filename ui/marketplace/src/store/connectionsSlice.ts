import {createAsyncThunk, createSlice} from '@reduxjs/toolkit';
import type {RootState} from './store';
import {
    Connection,
    connections,
    ConnectionState,
    ConnectionDisconnectResponse,
    ConnectionSetupFormResponse,
    ConnectionSetupResponse,
    isCompleteResponse,
    isErrorResponse,
    isFormResponse,
    isStaleContinuationError,
    isVerifyingResponse,
    ListConnectionsParams,
} from '@authproxy/api';

interface FormStep {
    connectionId: string;
    stepId: string;
    stepTitle?: string;
    stepDescription?: string;
    jsonSchema: Record<string, unknown>;
    uiSchema: Record<string, unknown>;
    data?: Record<string, unknown>;
}

function formStepFromResponse(response: ConnectionSetupFormResponse): FormStep {
    return {
        connectionId: response.metadata.target.id ?? '',
        stepId: response.status.stepId,
        stepTitle: response.status.stepTitle,
        stepDescription: response.status.stepDescription,
        jsonSchema: response.status.jsonSchema,
        uiSchema: response.status.uiSchema,
        data: response.status.data,
    };
}

// applySetupResponse updates state based on a setup-step response. Verifying responses
// set the polling marker; error responses populate verifyError; form responses populate
// currentFormStep; redirect and complete clear the in-flight setup UI.
function applySetupResponse(state: ConnectionsState, response: ConnectionSetupResponse): void {
    if (isFormResponse(response)) {
        state.currentFormStep = formStepFromResponse(response);
        state.verifyingConnectionId = null;
        state.verifyError = null;
        return;
    }
    if (isVerifyingResponse(response)) {
        state.verifyingConnectionId = response.metadata.target.id ?? null;
        state.currentFormStep = null;
        state.verifyError = null;
        return;
    }
    if (isErrorResponse(response)) {
        state.verifyError = {
            connectionId: response.metadata.target.id ?? '',
            message: response.status.error,
            canRetry: Boolean(response.status.canRetry),
        };
        state.verifyingConnectionId = null;
        state.currentFormStep = null;
        return;
    }

    // Redirect or complete — clear in-flight UI.
    state.currentFormStep = null;
    state.verifyingConnectionId = null;
    state.verifyError = null;
}

interface VerifyError {
    connectionId: string;
    message: string;
    canRetry: boolean;
}

interface ConnectionsState {
    items: Connection[];
    status: 'idle' | 'loading' | 'succeeded' | 'failed';
    error: string | null;
    initiatingConnection: boolean;
    initiationError: string | null;
    disconnectingConnection: boolean;
    disconnectionError: string | null;
    currentTaskId: string | null;
    currentFormStep: FormStep | null;
    submittingForm: boolean;
    formSubmitError: string | null;
    verifyingConnectionId: string | null;
    verifyError: VerifyError | null;
    retryingConnection: boolean;
    recentlyCompletedConnectionId: string | null;
}

const initialState: ConnectionsState = {
    items: [],
    status: 'idle',
    error: null,
    initiatingConnection: false,
    initiationError: null,
    disconnectingConnection: false,
    disconnectionError: null,
    currentTaskId: null,
    currentFormStep: null,
    submittingForm: false,
    formSubmitError: null,
    verifyingConnectionId: null,
    verifyError: null,
    retryingConnection: false,
    recentlyCompletedConnectionId: null,
};

export const fetchConnectionsAsync = createAsyncThunk(
    'connections/fetchConnections',
    async (state?: string) => {
        const params: ListConnectionsParams = state ? {state: state as ConnectionState, limit: 100} : {limit: 100};

        // Drain all pages, restarting once from page 1 if a continuation token goes stale (HTTP 410).
        for (let attempt = 0; attempt < 2; attempt++) {
            let allItems: Connection[] = [];
            let response = await connections.list(params);
            if (response.status === 200 && response.data.items) {
                allItems = allItems.concat(response.data.items);
            }

            try {
                while (response.data.metadata?.continue) {
                    response = await connections.list({continue: response.data.metadata.continue});
                    if (response.status === 200) {
                        allItems = allItems.concat(response.data.items);
                    } else {
                        return allItems;
                    }
                }
                return allItems;
            } catch (err) {
                if (attempt === 0 && isStaleContinuationError(err)) {
                    continue;
                }
                throw err;
            }
        }

        return [];
    }
);

export const initiateConnectionAsync = createAsyncThunk(
    'connections/initiateConnection',
    async ({connectorRef, returnToUrl}: {
        connectorRef: Parameters<typeof connections.initiate>[0],
        returnToUrl: string,
    }) => {
        const response = await connections.initiate(connectorRef, {returnToUrl});
        return response.data;
    }
);

export const submitConnectionFormAsync = createAsyncThunk(
    'connections/submitConnectionForm',
    async ({connectionId, stepId, data, returnToUrl}: {
        connectionId: string,
        stepId: string,
        data: unknown,
        returnToUrl?: string,
    }) => {
        const response = await connections.submit(connectionId, {stepId, data, returnToUrl});
        return response.data;
    }
);

export const abortConnectionAsync = createAsyncThunk(
    'connections/abortConnection',
    async (connectionId: string) => {
        await connections.abort(connectionId);
        return connectionId;
    }
);

export const cancelSetupConnectionAsync = createAsyncThunk(
    'connections/cancelSetupConnection',
    async (connectionId: string) => {
        await connections.cancelSetup(connectionId);
        return connectionId;
    }
);

export const getSetupStepAsync = createAsyncThunk(
    'connections/getSetupStep',
    async (request: string | { connectionId: string, returnToUrl?: string }) => {
        const connectionId = typeof request === 'string' ? request : request.connectionId;
        const returnToUrl = typeof request === 'string' ? undefined : request.returnToUrl;
        const response = await connections.getSetupStep(connectionId, returnToUrl);
        return response.data;
    }
);

export const reconfigureConnectionAsync = createAsyncThunk(
    'connections/reconfigureConnection',
    async (connectionId: string) => {
        const response = await connections.reconfigure(connectionId);
        return response.data;
    }
);

export const retryConnectionAsync = createAsyncThunk(
    'connections/retryConnection',
    async ({connectionId, returnToUrl}: { connectionId: string, returnToUrl?: string }) => {
        const response = await connections.retry(connectionId, {returnToUrl});
        return response.data;
    }
);

export const reauthConnectionAsync = createAsyncThunk(
    'connections/reauthConnection',
    async ({connectionId, returnToUrl}: { connectionId: string, returnToUrl?: string }) => {
        const response = await connections.reauth(connectionId, {returnToUrl});
        return response.data;
    }
);

export const disconnectConnectionAsync = createAsyncThunk(
    'connections/disconnectConnection',
    async (connectionId: string, _): Promise<ConnectionDisconnectResponse> => {
        const response = await connections.disconnect(connectionId);

        return response.data;
    }
);

export const connectionsSlice = createSlice({
    name: 'connections',
    initialState,
    reducers: {
        clearInitiationError: (state) => {
            state.initiationError = null;
        },
        clearDisconnectionError: (state) => {
            state.disconnectionError = null;
        },
        clearFormStep: (state) => {
            state.currentFormStep = null;
            state.formSubmitError = null;
        },
        clearVerifyState: (state) => {
            state.verifyingConnectionId = null;
            state.verifyError = null;
        },
        clearRecentlyCompletedConnection: (state) => {
            state.recentlyCompletedConnectionId = null;
        },
    },
    extraReducers: (builder) => {
        builder
            // Fetch connections
            .addCase(fetchConnectionsAsync.pending, (state) => {
                state.status = 'loading';
            })
            .addCase(fetchConnectionsAsync.fulfilled, (state, action) => {
                state.status = 'succeeded';
                state.items = action.payload;
            })
            .addCase(fetchConnectionsAsync.rejected, (state, action) => {
                state.status = 'failed';
                state.error = action.error.message || 'Failed to fetch connections';
            })

            // Initiate connection
            .addCase(initiateConnectionAsync.pending, (state) => {
                state.initiatingConnection = true;
                state.initiationError = null;
                state.currentFormStep = null;
                state.verifyingConnectionId = null;
                state.verifyError = null;
            })
            .addCase(initiateConnectionAsync.fulfilled, (state, action) => {
                state.initiatingConnection = false;
                applySetupResponse(state, action.payload);
                if (isCompleteResponse(action.payload)) {
                    state.recentlyCompletedConnectionId = action.payload.metadata.target.id ?? null;
                }
            })
            .addCase(initiateConnectionAsync.rejected, (state, action) => {
                state.initiatingConnection = false;
                state.initiationError = action.error.message || 'Failed to initiate connection';
            })

            // Submit connection form
            .addCase(submitConnectionFormAsync.pending, (state) => {
                state.submittingForm = true;
                state.formSubmitError = null;
            })
            .addCase(submitConnectionFormAsync.fulfilled, (state, action) => {
                state.submittingForm = false;
                applySetupResponse(state, action.payload);
                if (isCompleteResponse(action.payload)) {
                    state.recentlyCompletedConnectionId = action.payload.metadata.target.id ?? null;
                }
            })
            .addCase(submitConnectionFormAsync.rejected, (state, action) => {
                state.submittingForm = false;
                state.formSubmitError = action.error.message || 'Failed to submit form';
            })

            // Abort connection
            .addCase(abortConnectionAsync.fulfilled, (state, action) => {
                state.currentFormStep = null;
                state.verifyingConnectionId = null;
                state.verifyError = null;
                state.items = state.items.filter(conn => conn.metadata.id !== action.payload);
            })

            // Cancel setup (reconfigure abandonment on a ready connection)
            .addCase(cancelSetupConnectionAsync.fulfilled, (state, action) => {
                state.currentFormStep = null;
                state.verifyingConnectionId = null;
                state.verifyError = null;
                const idx = state.items.findIndex(c => c.metadata.id === action.payload);
                if (idx !== -1) {
                    state.items[idx] = {
                        ...state.items[idx],
                        status: {
                            ...state.items[idx].status,
                            setup: undefined,
                        },
                    };
                }
            })

            // Get setup step (resume / verify polling)
            .addCase(getSetupStepAsync.fulfilled, (state, action) => {
                applySetupResponse(state, action.payload);
                if (isCompleteResponse(action.payload)) {
                    state.recentlyCompletedConnectionId = action.payload.metadata.target.id ?? null;
                }
            })

            // Reconfigure connection
            .addCase(reconfigureConnectionAsync.pending, (state) => {
                state.initiatingConnection = true;
                state.initiationError = null;
            })
            .addCase(reconfigureConnectionAsync.fulfilled, (state, action) => {
                state.initiatingConnection = false;
                applySetupResponse(state, action.payload);
            })
            .addCase(reconfigureConnectionAsync.rejected, (state, action) => {
                state.initiatingConnection = false;
                state.initiationError = action.error.message || 'Failed to reconfigure connection';
            })

            // Retry connection
            .addCase(retryConnectionAsync.pending, (state) => {
                state.retryingConnection = true;
                state.verifyError = null;
            })
            .addCase(retryConnectionAsync.fulfilled, (state, action) => {
                state.retryingConnection = false;
                applySetupResponse(state, action.payload);
            })
            .addCase(retryConnectionAsync.rejected, (state, action) => {
                state.retryingConnection = false;
                state.initiationError = action.error.message || 'Failed to retry connection';
            })

            // Reauth connection — reuses the initiation pending/error flags so the existing
            // setup-flow rendering picks up the returned form/redirect without new UI state.
            .addCase(reauthConnectionAsync.pending, (state) => {
                state.initiatingConnection = true;
                state.initiationError = null;
            })
            .addCase(reauthConnectionAsync.fulfilled, (state, action) => {
                state.initiatingConnection = false;
                applySetupResponse(state, action.payload);
            })
            .addCase(reauthConnectionAsync.rejected, (state, action) => {
                state.initiatingConnection = false;
                state.initiationError = action.error.message || 'Failed to re-authenticate connection';
            })

            // Disconnect connection
            .addCase(disconnectConnectionAsync.pending, (state) => {
                state.disconnectingConnection = true;
                state.disconnectionError = null;
            })
            .addCase(disconnectConnectionAsync.fulfilled, (state, action) => {
                state.disconnectingConnection = false;
                state.currentTaskId = action.payload.status.taskId;

                // Update the connection in the items array
                const index = state.items.findIndex(conn => conn.metadata.id === action.payload.status.connection.metadata.id);
                if (index !== -1) {
                    state.items[index] = action.payload.status.connection;
                }
            })
            .addCase(disconnectConnectionAsync.rejected, (state, action) => {
                state.disconnectingConnection = false;
                state.disconnectionError = action.error.message || 'Failed to disconnect connection';
            });
    },
});

export const {
    clearInitiationError,
    clearDisconnectionError,
    clearFormStep,
    clearVerifyState,
    clearRecentlyCompletedConnection,
} = connectionsSlice.actions;

// Selectors
export const selectConnections = (state: RootState) => state.connections.items;
export const selectConnectionsStatus = (state: RootState) => state.connections.status;
export const selectConnectionsError = (state: RootState) => state.connections.error;
export const selectInitiatingConnection = (state: RootState) => state.connections.initiatingConnection;
export const selectInitiationError = (state: RootState) => state.connections.initiationError;
export const selectDisconnectingConnection = (state: RootState) => state.connections.disconnectingConnection;
export const selectDisconnectionError = (state: RootState) => state.connections.disconnectionError;
export const selectCurrentTaskId = (state: RootState) => state.connections.currentTaskId;

export const selectCurrentFormStep = (state: RootState) => state.connections.currentFormStep;
export const selectSubmittingForm = (state: RootState) => state.connections.submittingForm;
export const selectFormSubmitError = (state: RootState) => state.connections.formSubmitError;

export const selectVerifyingConnectionId = (state: RootState) => state.connections.verifyingConnectionId;
export const selectVerifyError = (state: RootState) => state.connections.verifyError;
export const selectRetryingConnection = (state: RootState) => state.connections.retryingConnection;
export const selectRecentlyCompletedConnectionId = (state: RootState) => state.connections.recentlyCompletedConnectionId;

// Helper selectors
export const selectActiveConnections = (state: RootState) =>
    state.connections.items.filter(conn => conn.status.lifecycle.state === ConnectionState.CONFIGURED);

export default connectionsSlice.reducer;
