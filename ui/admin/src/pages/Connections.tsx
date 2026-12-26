import * as React from 'react';
import { useEffect, useMemo, useRef, useState } from 'react';
import Grid from '@mui/material/Grid';
import Box from '@mui/material/Box';
import Typography from '@mui/material/Typography';
import {DataGrid, GridColDef, GridSortModel, GridEventListener} from '@mui/x-data-grid';
import Chip from '@mui/material/Chip';
import Stack from '@mui/material/Stack';
import FormControl from '@mui/material/FormControl';
import InputLabel from '@mui/material/InputLabel';
import Select from '@mui/material/Select';
import MenuItem from '@mui/material/MenuItem';
import {
    Connection,
    ConnectionState,
    isStaleContinuationError,
    listConnections,
    ListConnectionsParams,
    ConnectionList,
} from '@authproxy/api';
import dayjs from 'dayjs';
import { useNavigate } from 'react-router-dom';
import {useQueryState, parseAsInteger, parseAsStringLiteral, parseAsString} from 'nuqs'
import {useSelector} from "react-redux";
import {selectCurrentNamespaceMatcher} from "../store/namespacesSlice";
import {toSnakeCase} from '../util';
import {ResourceLabelChips} from '../components/ResourceMetadataFields';

function renderState(state: ConnectionState) {
    const colors: Record<ConnectionState, "default" | "success" | "error" | "info" | "warning" | "primary" | "secondary"> = {
        [ConnectionState.SETUP]: 'primary',
        [ConnectionState.CONFIGURED]: 'success',
        [ConnectionState.DISABLED]: 'error',
        [ConnectionState.DISCONNECTING]: 'warning',
        [ConnectionState.DISCONNECTED]: 'default'
    };

    return <Chip label={state} color={colors[state]} size="small" />;
}

export const columns: GridColDef<Connection>[] = [
    { field: 'name',
        headerName: 'Name',
        flex: 0.8,
        minWidth: 120,
        sortable: true,
        valueGetter: (_, row) => row.metadata.name,
    },
    { field: 'id',
        headerName: 'ID',
        flex: 0.8,
        minWidth: 110,
        sortable: true,
        valueGetter: (_, row) => row.metadata.id,
    },
    { field: 'namespace',
        headerName: 'Namespace',
        flex: 0.4,
        minWidth: 90,
        sortable: true,
        valueGetter: (_, row) => row.metadata.namespace,
    },
    {
        field: 'state',
        headerName: 'State',
        flex: 0.4,
        minWidth: 80,
        sortable: true,
        valueGetter: (_, row) => row.status.lifecycle.state,
        renderCell: (params) => renderState(params.value as ConnectionState),
    },
    {
        field: 'labels',
        headerName: 'Labels',
        flex: 0.7,
        minWidth: 120,
        sortable: false,
        valueGetter: (_, row) => row.metadata.labels,
        renderCell: (params) => <ResourceLabelChips labels={params.value as Record<string, string> | undefined}/>,
    },
    {
        field: 'connector.name',
        headerName: 'Connector Name',
        flex: 0.6,
        minWidth: 100,
        sortable: false,
        valueGetter: (_, row) => row.spec.connectorRef.name || '',
    },
    {
        field: 'connector.id',
        headerName: 'Connector ID',
        flex: 0.8,
        minWidth: 80,
        sortable: false,
        valueGetter: (_, row) => row.spec.connectorRef.id || '',
    },
    {
        field: 'connector.generation',
        headerName: 'Connector Generation',
        flex: 0.4,
        minWidth: 80,
        sortable: false,
        valueGetter: (_, row) => row.spec.connectorRef.generation,
    },
    {
        field: 'createdAt',
        headerName: 'Created At',
        headerAlign: 'right',
        align: 'right',
        flex: 1,
        minWidth: 80,
        sortable: true,
        valueGetter: (_, row) => {
            return dayjs(row.metadata.createdAt).format('MMM DD, YYYY, h:mm A');
        }

    },
    {
        field: 'updatedAt',
        headerName: 'Updated At',
        headerAlign: 'right',
        align: 'right',
        flex: 1,
        minWidth: 100,
        sortable: true,
        valueGetter: (_, row) => {
            return dayjs(row.metadata.updatedAt).format('MMM DD, YYYY, h:mm A');
        }

    },
];

export default function Connections() {
    const defaultPageSize = 20;
    const stateOptions = useMemo(() => [
        { label: 'All', value: '' },
        { label: 'Created', value: ConnectionState.SETUP },
        { label: 'Ready', value: ConnectionState.CONFIGURED },
        { label: 'Disabled', value: ConnectionState.DISABLED },
        { label: 'Disconnecting', value: ConnectionState.DISCONNECTING },
        { label: 'Disconnected', value: ConnectionState.DISCONNECTED },
    ], []);
    const stateVals = useMemo(() => stateOptions.map(opt => opt.value), [stateOptions]);
    const navigate = useNavigate();
    const namespaceMatcher = useSelector(selectCurrentNamespaceMatcher);

    const [rows, setRows] = useState<Connection[]>([]);
    const [rowCount, setRowCount] = useState<number>(-1);
    const [loading, setLoading] = useState<boolean>(false);
    const [error, setError] = useState<string | null>(null);

    const [page, setPage] = useQueryState<number>('page', parseAsInteger.withDefault(1));
    const [pageSize, setPageSize] = useQueryState<number>('pageSize', parseAsInteger.withDefault(defaultPageSize));
    const [stateFilter, setStateFilter] = useQueryState<string>('state', parseAsStringLiteral(stateVals).withDefault('')); // empty = all
    const [sort, setSort] = useQueryState<string>('sort', parseAsString.withDefault(''));

    const [hasNextPage, setHasNextPage] = useState<boolean>(false);

    // Simple cache to allow going back without re-fetching
    const responsesCacheRef = useRef<ConnectionList[]>([]);
    const pageRequestCacheRef = useRef<Set<number>>(new Set());

    // Handle row click with meta/ctrl key checking
    const handleRowClick: GridEventListener<'rowClick'> = (params, event) => {
        // Get the ID of the clicked row
        const id = params.id;

        // Determine the URL for this item
        const itemUrl = `/connections/${id}`;

        // Handle ctrl/cmd+click or middle click (open in new tab)
        if (event.ctrlKey || event.metaKey || event.button === 1) {
            window.open(itemUrl, '_blank');
        } else {
            // Regular click - navigate in current tab
            navigate(itemUrl);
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

                const params: ListConnectionsParams = prevResp?.metadata?.continue ? {continue: prevResp.metadata.continue} : {
                    state: (stateFilter as ConnectionState) || undefined,
                    namespace: namespaceMatcher,
                    orderBy: sort || undefined,
                    limit: pageSize,
                };

                const resp = await listConnections(params);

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
            setError(e?.message || 'Failed to load connections');
        } finally {
            setLoading(false);
        }
    };

    // Initial load and when filter/pageSize changes
    useEffect(() => {
        // Reset continuation cache and immediately fetch first page to ensure initial load
        resetPagination();
        fetchPage(1);
    }, [namespaceMatcher, pageSize, sort, stateFilter]);

    useEffect(() => {
        fetchPage(page);
    }, [page]);

    return (
        <Box sx={{width: '100%', maxWidth: {sm: '100%', md: '1700px'}}}>
            <Typography component="h2" variant="h6" sx={{mb: 2}}>
                Connections
            </Typography>
            <Stack direction="row" spacing={2} alignItems="center" sx={{ mb: 2 }}>
                <FormControl size="small" sx={{ minWidth: 220 }}>
                    <InputLabel id="state-filter-label">State</InputLabel>
                    <Select
                        labelId="state-filter-label"
                        value={stateFilter}
                        label="State"
                        onChange={(e) => setStateFilter(e.target.value)}
                    >
                        {stateOptions.map(opt => (
                            <MenuItem key={opt.label} value={opt.value}>{opt.label}</MenuItem>
                        ))}
                    </Select>
                </FormControl>
            </Stack>

            <style>
                {`
                  .clickable-row {
                    cursor: pointer;
                  }
                `}
            </style>
            <Grid size={{xs: 12, lg: 12}}>
                <DataGrid
                    autoHeight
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
                    disableColumnResize
                    density="compact"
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
        </Box>
    );
}
