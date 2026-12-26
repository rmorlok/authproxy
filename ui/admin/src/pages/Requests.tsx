import * as React from 'react';
import { useEffect, useMemo, useRef, useState } from 'react';
import Grid from '@mui/material/Grid';
import Box from '@mui/material/Box';
import Drawer from '@mui/material/Drawer';
import Typography from '@mui/material/Typography';
import {DataGrid, GridColDef, GridSortModel, GridEventListener} from '@mui/x-data-grid';
import Stack from '@mui/material/Stack';
import FormControl from '@mui/material/FormControl';
import InputLabel from '@mui/material/InputLabel';
import Select from '@mui/material/Select';
import MenuItem from '@mui/material/MenuItem';
import {
    isStaleContinuationError, RequestEvent, RequestEventList,
    RequestType, ResponseSource, ListRequestEventsParams, listRequestEvents
} from '@authproxy/api';
import { Link as RouterLink } from 'react-router-dom';
import Link from '@mui/material/Link';
import dayjs from 'dayjs';
import Chip from '@mui/material/Chip';
import TextField from '@mui/material/TextField';
import {HttpStatusChip, Duration, toSnakeCase} from '../util';
import {useQueryState, parseAsInteger, parseAsStringLiteral, parseAsString} from 'nuqs'
import RequestDetail from "../components/RequestDetail";
import {useSelector} from "react-redux";
import {selectCurrentNamespaceMatcher} from "../store/namespacesSlice";
import {ResourceLabelChips} from '../components/ResourceMetadataFields';

export const columns: (GridColDef<RequestEvent> & {hideInitial?: boolean})[] = [
    {
        field: 'timestamp',
        headerName: 'Timestamp',
        minWidth: 220,
        sortable: true,
        valueGetter: (_, row) => {
            return dayjs(row.metadata.createdAt).format('YYYY-MM-DDTHH:mm:ssZ[Z]');
        }
    },
    {
        field: 'method',
        headerName: 'Method',
        align: 'center',
        sortable: true,
        valueGetter: (_, row) => row.spec.request.method,
    },
    {
        field: 'responseStatusCode',
        headerName: 'Status',
        sortable: true,
        align: 'center',
        valueGetter: (_, row) => row.spec.response.statusCode,
        renderCell: (params) => (<HttpStatusChip value={params.value} />),
    },
    {
        // Visible by default — tells operators at a glance whether a 429
        // came from the 3rd party or from one of authproxy's own rate
        // limiters.
        field: 'responseSource',
        headerName: 'Source',
        description: 'who produced the response (upstream / connector rate limiter / rate limit resource)',
        sortable: true,
        valueGetter: (_, row) => row.spec.response.source,
        renderCell: (params) => {
            const v = (params.value as ResponseSource) || ResponseSource.UPSTREAM;
            const label = v === ResponseSource.UPSTREAM ? 'upstream'
                : v === ResponseSource.CONNECTOR_RATE_LIMITER ? 'connector RL'
                : v === ResponseSource.RATE_LIMIT ? 'rate limit'
                : v;
            const color = v === ResponseSource.UPSTREAM ? 'default' : 'warning';
            return <Chip label={label} size="small" color={color as any} variant="outlined" />;
        },
    },
    {
        // Hidden by default — only meaningful for the small fraction of
        // requests where a rate-limit resource fired. When present, link
        // to the rate-limiter detail page so operators can jump straight
        // to the rule that produced the 429.
        field: 'rateLimitId',
        headerName: 'Rate Limit',
        description: 'ID of the rate-limit resource that fired (if any)',
        sortable: true,
        hideInitial: true,
        minWidth: 220,
        valueGetter: (_, row) => row.spec.rateLimit?.rateLimitRef.id,
        renderCell: (params) => {
            const id = params.value as string;
            if (!id) return null;
            return (
                <Link
                    component={RouterLink}
                    to={`/rate-limits/${id}`}
                    onClick={(e) => e.stopPropagation()}
                    underline="hover"
                >
                    {id}
                </Link>
            );
        },
    },
    {
        field: 'type',
        headerName: 'Type',
        sortable: true,
        valueGetter: (_, row) => row.spec.requestType,
    },
    {
        field: 'requestId',
        headerName: 'ID',
        sortable: true,
        hideInitial: true,
        valueGetter: (_, row) => row.metadata.id,
    },
    {
        field: 'correlationId',
        headerName: 'Correlation ID',
        sortable: true,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.correlationId,
    },
    {
        field: 'namespace',
        headerName: 'Namespace',
        sortable: true,
        valueGetter: (_, row) => row.spec.namespaceRef.id || row.spec.namespaceRef.name,
    },
    {
        field: 'duration',
        headerName: 'Duration',
        sortable: true,
        valueGetter: (_, row) => row.spec.durationMilliseconds,
        renderCell: (params) => (<Duration value={params.value} />),

    },
    {
        field: 'connectionId',
        headerName: 'Connection ID',
        minWidth: 290,
        sortable: true,
        valueGetter: (_, row) => row.spec.connectionRef?.id,
    },
    {
        field: 'connectorGeneration',
        headerName: 'Connector Generation',
        sortable: false,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.connectorRef?.generation,
    },
    {
        field: 'labels',
        headerName: 'Labels',
        sortable: false,
        minWidth: 200,
        hideInitial: true,
        valueGetter: (_, row) => row.metadata.labels,
        renderCell: (params) => <ResourceLabelChips labels={params.value as Record<string, string> | undefined}/>,
    },
    {
        field: 'host',
        headerName: 'Host',
        sortable: true,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.request.host,
    },
    {
        field: 'scheme',
        headerName: 'Scheme',
        sortable: true,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.request.scheme,
    },
    {
        field: 'path',
        headerName: 'Path',
        sortable: true,
        minWidth: 200,
        flex: 1,
        valueGetter: (_, row) => row.spec.request.path,
    },
    {
        field: 'requestHttpVersion',
        headerName: 'Req. HTTP Version',
        sortable: true,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.request.httpVersion,
    },
    {
        field: 'requestSizeBytes',
        headerName: 'Req. Size',
        description: 'request size in bytes',
        sortable: true,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.request.sizeBytes,
    },
    {
        field: 'requestMimeType',
        headerName: 'Req. Mime Type',
        description: 'request mime type',
        sortable: true,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.request.mimeType,
    },
    {
        field: 'responseHttpVersion',
        headerName: 'Resp. HTTP Version',
        description: 'response http version',
        sortable: false,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.response.httpVersion,
    },
    {
        field: 'responseSizeBytes',
        headerName: 'Size',
        description: 'response size in bytes',
        sortable: false,
        valueGetter: (_, row) => row.spec.response.sizeBytes,
    },
    {
        field: 'responseMimeType',
        headerName: 'Mime Type',
        description: 'response mime type',
        sortable: false,
        minWidth: 250,
        valueGetter: (_, row) => row.spec.response.mimeType,
    },
    {
        field: 'responseError',
        headerName: 'Error',
        description: 'error message from executing request',
        sortable: false,
        valueGetter: (_, row) => row.spec.response.error,
    },
    {
        field: 'internalTimeout',
        headerName: 'Timeout',
        description: 'did request recording timeout before completing',
        sortable: false,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.internalTimeout,
    },
    {
        field: 'requestCancelled',
        headerName: 'Cancelled',
        description: 'was the request cancelled before the full body was consumed',
        sortable: false,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.requestCancelled,
    },
    {
        field: 'fullRequestRecorded',
        headerName: 'Full',
        description: 'was the full request/response recorded',
        sortable: false,
        hideInitial: true,
        valueGetter: (_, row) => row.spec.captureAvailable,
    },
];

const columnVisibilityModel = columns.filter(c => c.hideInitial).reduce((acc, col) => {
        acc[col.field] = false;
        return acc;
    }, {} as Record<string, boolean>);

export default function Requests() {
    const defaultPageSize = 20;
    const stateOptions = useMemo(() => [
        { label: 'All', value: '' },
        { label: 'Global', value: RequestType.GLOBAL },
        { label: 'Proxy', value: RequestType.PROXY },
        { label: 'OAuth', value: RequestType.OAUTH },
        { label: 'Public', value: RequestType.PUBLIC },
    ], []);
    const stateVals = useMemo(() => stateOptions.map(opt => opt.value), [stateOptions]);
    const namespaceMatcher = useSelector(selectCurrentNamespaceMatcher);

    const [rows, setRows] = useState<RequestEvent[]>([]);
    const [rowCount, setRowCount] = useState<number>(-1);
    const [loading, setLoading] = useState<boolean>(false);
    const [error, setError] = useState<string | null>(null);
    const [drawerOpen, setDrawerOpen] = useState<boolean>(false);

    const [page, setPage] = useQueryState<number>('page', parseAsInteger.withDefault(1));
    const [pageSize, setPageSize] = useQueryState<number>('pageSize', parseAsInteger.withDefault(defaultPageSize));
    const [typeFilter, setTypeFilter] = useQueryState<string>('type', parseAsStringLiteral(stateVals).withDefault('')); // empty = all
    const [sort, setSort] = useQueryState<string>('sort', parseAsString.withDefault(''));
    const [labelSelector, setLabelSelector] = useQueryState<string>('labelSelector', parseAsString.withDefault(''));
    const [requestId, setRequestId] = useQueryState<string>('id', parseAsString.withDefault(''));

    const [hasNextPage, setHasNextPage] = useState<boolean>(false);

    // Simple cache to allow going back without re-fetching
    const responsesCacheRef = useRef<RequestEventList[]>([]);
    const pageRequestCacheRef = useRef<Set<number>>(new Set());

    // Handle row click with meta/ctrl key checking
    const handleRowClick: GridEventListener<'rowClick'> = (params, event) => {
        // Get the ID of the clicked row
        const id = params.id;

        // Determine the URL for this item
        const itemUrl = `/requests/${id}`;

        // Handle ctrl/cmd+click or middle click (open in new tab)
        if (event.ctrlKey || event.metaKey || event.button === 1) {
            window.open(itemUrl, '_blank');
        } else {
            // Regular click - open drawer
            setRequestId(params.id.toString());
        }
    };

    const handleSortModelChange = React.useCallback((sortModel: GridSortModel) => {
        if(sortModel.length === 0) {
            setSort('');
        } else {
            const sortField = sortModel[0].field;
            const sortDir = sortModel[0].sort === 'desc' ? 'desc' : 'asc';
            setSort(`${toSnakeCase(sortField)} ${sortDir}`);
        }
    }, []);

    const resetPagination = () => {
        responsesCacheRef.current = [];
        pageRequestCacheRef.current = new Set();
        setHasNextPage(false);
        setPage(1);
        setRowCount(-1);
    };

    const fetchPage = async (targetPageOneBased: number, retriedStale = false) => {
        const targetPageZeroBased = targetPageOneBased - 1;
        // Require stepping forward: if asking to jump ahead more than one page without a continuation token, fetch sequentially
        setLoading(true);
        setHasNextPage(false);
        setError(null);
        try {
            // If we have it cached, use it
            const cached = responsesCacheRef.current[targetPageZeroBased];
            if (cached) {
                setRows(cached.items);
                setLoading(false);
                setHasNextPage(!!cached.metadata?.continue);
                return;
            }

            // If we don't have the continuation token for this page yet, advance sequentially from the last known page
            while (responsesCacheRef.current.length <= targetPageZeroBased && (
                    responsesCacheRef.current.length === 0 ||
                    !!responsesCacheRef.current[responsesCacheRef.current.length - 1].metadata?.continue
                )
                ) {
                const thisPage = responsesCacheRef.current.length;
                // Avoid multiple calls for the same page
                if (pageRequestCacheRef.current.has(thisPage)) {
                    return;
                }
                pageRequestCacheRef.current.add(thisPage);

                const prevResp = responsesCacheRef.current[responsesCacheRef.current.length - 1];

                const params: ListRequestEventsParams = prevResp?.metadata?.continue ? {continue: prevResp.metadata.continue} : {
                    namespace: namespaceMatcher,
                    requestType: (typeFilter as RequestType) || undefined,
                    labelSelector: labelSelector || undefined,
                    orderBy: sort || undefined,
                    limit: pageSize,
                };

                const resp = await listRequestEvents(params);

                if(resp.status !== 200) {
                    setError("Failed to fetch page of results from server");
                    return;
                }

                responsesCacheRef.current[thisPage] = resp.data; // This handles cases where the same page is requested multiple times
            }

            const data = responsesCacheRef.current[targetPageZeroBased];
            setRows(data?.items || []);

            const hnp = !!data?.metadata?.continue;
            setHasNextPage(hnp);

            if(!hnp) {
                setRowCount(responsesCacheRef.current.map((v) => v.items.length).reduceRight((acc, val)=> acc+val, 0));
            }
        } catch (e: any) {
            // Restart from page 1 once when the server reports a stale continuation token (HTTP 410).
            if (!retriedStale && targetPageOneBased > 1 && isStaleContinuationError(e)) {
                resetPagination();
                await fetchPage(1, true);
                return;
            }
            setError(e?.message || 'Failed to load requests');
        } finally {
            setLoading(false);
        }
    };

    // Initial load and when filter/pageSize changes
    useEffect(() => {
        // Reset continuation cache and immediately fetch first page to ensure initial load
        resetPagination();
        fetchPage(1);
    }, [namespaceMatcher, pageSize, sort, typeFilter, labelSelector]);

    useEffect(() => {
        fetchPage(page);
    }, [page]); // TODO: only page?

    useEffect(() => {
        setDrawerOpen(requestId !== '');
    }, [requestId]);

    return (
        <Box sx={{width: '100%', maxWidth: {sm: '100%', md: '1700px'}}}>
            <Typography component="h2" variant="h6" sx={{mb: 2}}>
                Requests
            </Typography>
            <Stack direction="row" spacing={2} alignItems="center" sx={{ mb: 2 }}>
                <FormControl size="small" sx={{ minWidth: 220 }}>
                    <InputLabel id="type-filter-label">Request Type</InputLabel>
                    <Select
                        labelId="type-filter-label"
                        value={typeFilter}
                        label="Request Type"
                        onChange={(e) => setTypeFilter(e.target.value)}
                    >
                        {stateOptions.map(opt => (
                            <MenuItem key={opt.label} value={opt.value}>{opt.label}</MenuItem>
                        ))}
                    </Select>
                </FormControl>
                <TextField
                    size="small"
                    label="Label Selector"
                    placeholder="env=prod,team=api"
                    value={labelSelector}
                    onChange={(e) => setLabelSelector(e.target.value)}
                    sx={{ minWidth: 260 }}
                />
            </Stack>

            <Grid size={{xs: 12, lg: 12}}>
                <style>
                    {`
                  .clickable-row {
                    cursor: pointer;
                  }
                `}
                </style>
                <DataGrid
                    rows={rows}
                    columns={columns}
                    getRowId={(row) => row.metadata.id}
                    getRowClassName={(params) =>
                        params.indexRelativeToCurrentPage % 2 === 0 ? 'clickable-row even' : 'clickable-row odd'
                    }
                    loading={loading}
                    sortingMode="server"
                    onSortModelChange={handleSortModelChange}
                    paginationMode="server"
                    paginationModel={{ page: page-1, pageSize }}
                    paginationMeta={{hasNextPage}}
                    onPaginationModelChange={(model) => {
                        console.log(model);
                        // DataGrid uses 0-based page index
                        if (model.pageSize !== pageSize) setPageSize(model.pageSize);
                        if (model.page !== page-1) setPage(model.page+1);
                    }}
                    pageSizeOptions={[2, 5, 10, 20, 50, 100]}
                    rowCount={rowCount}
                    onRowClick={handleRowClick}
                    hideFooterSelectedRowCount
                    density="compact"
                    autosizeOnMount={true}
                    initialState={{
                        columns: {
                            columnVisibilityModel,
                        }
                    }}
                    slots={{}}
                    slotProps={{
                        filterPanel: {
                            filterFormProps: {
                                logicOperatorInputProps: {
                                    variant: 'outlined',
                                    size: 'small',
                                },
                                columnInputProps: {
                                    variant: 'outlined',
                                    size: 'small',
                                    sx: { mt: 'auto' },
                                },
                                operatorInputProps: {
                                    variant: 'outlined',
                                    size: 'small',
                                    sx: { mt: 'auto' },
                                },
                                valueInputProps: {
                                    InputComponentProps: {
                                        variant: 'outlined',
                                        size: 'small',
                                    },
                                },
                            },
                        },
                    }}
                />
                {error && (
                    <Typography color="error" sx={{ mt: 1 }}>{error}</Typography>
                )}
            </Grid>
            <Drawer
                anchor="right"
                open={drawerOpen}
                onClose={() => setRequestId('')}
            >
                <Box sx={{width: {xs: '100vw', sm: 520, md: 720}, pl: 2}}>
                    {(() => {
                        const rec = rows.find(r => r.metadata.id === requestId);
                        if (!requestId) return null;
                        return (
                            <RequestDetail
                                requestId={requestId}
                                record={rec}
                                onClose={() => setRequestId('')}
                                showOpenFullPage={true} />
                        );
                    })()}
                </Box>
            </Drawer>
        </Box>
    );
}
