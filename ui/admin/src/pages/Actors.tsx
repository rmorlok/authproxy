import * as React from 'react';
import { useEffect, useRef, useState } from 'react';
import Grid from '@mui/material/Grid';
import Box from '@mui/material/Box';
import Typography from '@mui/material/Typography';
import {DataGrid, GridColDef, GridSortModel} from '@mui/x-data-grid';
import {
    isStaleContinuationError, listActors, Actor, ActorList, ListActorsParams
} from '@authproxy/api';
import dayjs from 'dayjs';
import {useQueryState, parseAsInteger, parseAsString} from 'nuqs'
import {useNavigate} from 'react-router-dom';
import {useSelector} from 'react-redux';
import {selectCurrentNamespaceMatcher} from '../store/namespacesSlice';
import {toSnakeCase} from '../util';
import {ResourceLabelChips} from '../components/ResourceMetadataFields';

export const columns: GridColDef<Actor>[] = [
    {
        field: 'name',
        headerName: 'Name',
        flex: 0.8,
        minWidth: 120,
        sortable: true,
        valueGetter: (_, row) => row.metadata.name,
    },
    {
        field: 'id',
        headerName: 'ID',
        flex: 0.8,
        minWidth: 110,
        sortable: true,
        valueGetter: (_, row) => row.metadata.id,
    },
    {
        field: 'externalId',
        headerName: 'External ID',
        flex: 0.4,
        minWidth: 80,
        sortable: true,
        valueGetter: (_, row) => row.spec.externalId,
    },
    {
        field: 'namespace',
        headerName: 'Namespace',
        flex: 0.5,
        minWidth: 90,
        sortable: true,
        valueGetter: (_, row) => row.metadata.namespace,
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
        field: 'createdAt',
        headerName: 'Created At',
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
        flex: 1,
        minWidth: 100,
        sortable: true,
        valueGetter: (_, row) => {
            return dayjs(row.metadata.updatedAt).format('MMM DD, YYYY, h:mm A');
        }

    },
];

export default function Actors() {
    const navigate = useNavigate();
    const namespaceMatcher = useSelector(selectCurrentNamespaceMatcher);
    const defaultPageSize = 20;

    const [rows, setRows] = useState<Actor[]>([]);
    const [rowCount, setRowCount] = useState<number>(-1);
    const [loading, setLoading] = useState<boolean>(false);
    const [error, setError] = useState<string | null>(null);

    const [page, setPage] = useQueryState<number>('page', parseAsInteger.withDefault(1));
    const [pageSize, setPageSize] = useQueryState<number>('pageSize', parseAsInteger.withDefault(defaultPageSize));
    const [sort, setSort] = useQueryState<string>('sort', parseAsString.withDefault(''));

    const [hasNextPage, setHasNextPage] = useState<boolean>(false);

    // Simple cache to allow going back without re-fetching
    const responsesCacheRef = useRef<ActorList[]>([]);
    const pageRequestCacheRef = useRef<Set<number>>(new Set());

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

                const params: ListActorsParams = prevResp?.metadata?.continue ? {continue: prevResp.metadata.continue} : {
                    namespace: namespaceMatcher,
                    orderBy: sort || undefined,
                    limit: pageSize,
                };

                const resp = await listActors(params);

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
            setError(e?.message || 'Failed to load actors');
        } finally {
            setLoading(false);
        }
    };

    // Initial load and when filter/pageSize changes
    useEffect(() => {
        // Reset continuation cache and immediately fetch first page to ensure initial load
        resetPagination();
        fetchPage(1);
    }, [namespaceMatcher, pageSize, sort]);

    useEffect(() => {
        fetchPage(page);
    }, [page]);

    return (
        <Box sx={{width: '100%', maxWidth: {sm: '100%', md: '1700px'}}}>
            <Typography component="h2" variant="h6" sx={{mb: 2}}>
                Actors
            </Typography>

            <Grid size={{xs: 12, lg: 12}}>
                <DataGrid
                    autoHeight
                    rows={rows}
                    columns={columns}
                    getRowId={(row) => row.metadata.id}
                    getRowClassName={(params) =>
                        params.indexRelativeToCurrentPage % 2 === 0 ? 'even' : 'odd'
                    }
                    onRowClick={(params) => navigate(`/actors/${params.row.metadata.id}`)}
                    sx={{cursor: 'pointer'}}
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
