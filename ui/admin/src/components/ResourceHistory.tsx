import React, {useCallback, useEffect, useRef, useState} from 'react';
import {Link as RouterLink} from 'react-router-dom';
import Alert from '@mui/material/Alert';
import Box from '@mui/material/Box';
import Button from '@mui/material/Button';
import Chip from '@mui/material/Chip';
import CircularProgress from '@mui/material/CircularProgress';
import IconButton from '@mui/material/IconButton';
import Link from '@mui/material/Link';
import Stack from '@mui/material/Stack';
import Table from '@mui/material/Table';
import TableBody from '@mui/material/TableBody';
import TableCell from '@mui/material/TableCell';
import TableContainer from '@mui/material/TableContainer';
import TableHead from '@mui/material/TableHead';
import TableRow from '@mui/material/TableRow';
import Tooltip from '@mui/material/Tooltip';
import Typography from '@mui/material/Typography';
import RefreshIcon from '@mui/icons-material/Refresh';
import dayjs from 'dayjs';
import {resourceEvents} from '@authproxy/api';
import type {ResourceEvent, ResourceEventResourceKind} from '@authproxy/api';

/** Changes added to the list each time the reader asks for more. */
const PAGE_SIZE = 20;

/**
 * Most requests one click makes. Each request covers a limited part of the
 * event stream and can come back empty while older changes exist, so a quiet
 * resource on a busy server takes several to find.
 */
const MAX_REQUESTS_PER_LOAD = 10;

/**
 * How far the history has been read.
 * - `unknown`: no answer yet, so whether the reader may see it isn't known.
 * - `hidden`: the reader has no permission for this resource's events.
 * - `partial`: there may be older changes.
 * - `complete`: every retained change is shown.
 */
type Progress = 'unknown' | 'hidden' | 'partial' | 'complete';

/** Colors that make a resource's beginning and end stand out from edits. */
function changeColor(change: string): 'default' | 'success' | 'error' {
  if (change === 'created') return 'success';
  if (change === 'deleted') return 'error';
  return 'default';
}

/**
 * Lists a resource's recent changes, newest first, from the resource event
 * stream. It shows what changed, when and by whom, but no values. It renders
 * nothing when the signed-in actor may not see events for the resource.
 *
 * For a namespace, `id` and `namespace` are both its path.
 */
export default function ResourceHistory({kind, id, namespace}: {
  kind: ResourceEventResourceKind;
  id: string;
  namespace: string;
}) {
  const [events, setEvents] = useState<ResourceEvent[]>([]);
  const [progress, setProgress] = useState<Progress>('unknown');
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // Token for the next older page, and the load in progress. Starting another
  // load aborts it, so answers for an earlier resource are never shown.
  const continueToken = useRef<string | undefined>(undefined);
  const activeLoad = useRef<AbortController | null>(null);

  /** Reads the next older changes, or starts again from the newest. */
  const load = useCallback(async (restart: boolean) => {
    activeLoad.current?.abort();
    const controller = new AbortController();
    activeLoad.current = controller;

    if (restart) continueToken.current = undefined;
    let replace = restart;
    setLoading(true);
    setError(null);

    try {
      let found = 0;
      for (let request = 0; request < MAX_REQUESTS_PER_LOAD && found < PAGE_SIZE; request++) {
        const limit = PAGE_SIZE - found;
        const {data} = await resourceEvents.list(
          continueToken.current
            ? {continue: continueToken.current, limit}
            : {before: 'latest', kind: [kind], resourceId: [id], namespace, limit},
          {signal: controller.signal},
        );
        if (controller.signal.aborted) return;

        if (!data.metadata.permitted) {
          setEvents([]);
          setProgress('hidden');
          return;
        }

        continueToken.current = data.metadata.continue;
        found += data.items.length;
        const append = !replace;
        replace = false;
        setEvents((current) => append ? [...current, ...data.items] : data.items);
        setProgress(data.metadata.caughtUp ? 'complete' : 'partial');
        if (data.metadata.caughtUp) return;
      }
    } catch (err: any) {
      if (controller.signal.aborted) return;
      // The server answers 403 when the actor has no event permission at all.
      if (err?.response?.status === 403) {
        setEvents([]);
        setProgress('hidden');
        return;
      }
      setError(err?.response?.data?.error || err?.message || 'Failed to load history');
    } finally {
      if (activeLoad.current === controller) setLoading(false);
    }
  }, [kind, id, namespace]);

  useEffect(() => {
    setEvents([]);
    setProgress('unknown');
    void load(true);
    return () => activeLoad.current?.abort();
  }, [load]);

  // Showing the section before the first answer would make it flash for a
  // reader who may not see it.
  if (progress === 'hidden' || (progress === 'unknown' && !error)) return null;

  return (
    <Box component="section" aria-label="History">
      <Stack direction="row" spacing={1} alignItems="center" sx={{mt: 1}}>
        <Typography variant="h6">History</Typography>
        <Tooltip title="Refresh">
          <span>
            <IconButton size="small" aria-label="Refresh history" onClick={() => void load(true)} disabled={loading}>
              <RefreshIcon fontSize="inherit"/>
            </IconButton>
          </span>
        </Tooltip>
      </Stack>
      <Typography variant="body2" color="text.secondary">
        Shows recent changes only. The server deletes older ones, after 7 days by default.
      </Typography>

      {events.length > 0 && (
        <TableContainer sx={{mt: 1}}>
          <Table size="small" aria-label="Changes">
            <TableHead>
              <TableRow>
                <TableCell>Time</TableCell>
                <TableCell>Changed</TableCell>
                <TableCell>By</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {events.map((event) => (
                <TableRow key={event.metadata.sequence}>
                  <TableCell sx={{whiteSpace: 'nowrap'}}>
                    {dayjs(event.metadata.occurredAt).format('MMM DD, YYYY, h:mm:ss A')}
                  </TableCell>
                  <TableCell>
                    <Stack direction="row" spacing={0.5} flexWrap="wrap" sx={{rowGap: 0.5}}>
                      {event.changes.map((change) => (
                        <Chip key={change} label={change} color={changeColor(change)} size="small" variant="outlined"/>
                      ))}
                    </Stack>
                  </TableCell>
                  <TableCell sx={{wordBreak: 'break-all'}}>
                    {event.actor?.id ? (
                      <Link component={RouterLink} to={`/actors/${event.actor.id}`}>{event.actor.id}</Link>
                    ) : (
                      <Typography variant="body2" color="text.secondary">Background change</Typography>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}

      {!loading && !error && events.length === 0 && (
        <Typography variant="body2" sx={{mt: 1}}>
          {progress === 'complete' ? 'No recent changes.' : 'No changes found yet.'}
        </Typography>
      )}
      {error && (
        <Alert
          severity="error"
          sx={{mt: 1}}
          action={<Button color="inherit" size="small" onClick={() => void load(true)}>Try again</Button>}
        >
          {error}
        </Alert>
      )}
      {loading && <CircularProgress size={20} sx={{mt: 1}} aria-label="Loading history"/>}
      {!loading && !error && progress === 'partial' && (
        <Button size="small" sx={{mt: 1}} onClick={() => void load(false)}>
          {events.length > 0 ? 'Show older changes' : 'Keep looking'}
        </Button>
      )}
    </Box>
  );
}
