import type { AxiosRequestConfig } from 'axios';
import { client } from './client';
import { ManagedResourceKind, ObjectReference, TypeMeta } from './common';

// Resource events say that a resource changed, never its values. They mirror
// the resource event stream at GET /api/v1/resource-events.

export const RESOURCE_EVENT_KIND = 'ResourceEvent' as const;

/** Kinds of resource whose changes are published. */
export type ResourceEventResourceKind = ManagedResourceKind | 'Tool' | 'ToolSet';

/** Aspects of a resource that an event can say changed. */
export type ResourceEventChange =
  | 'created'
  | 'state'
  | 'labels'
  | 'spec'
  | 'deleted'
  | 'annotations'
  | 'membership';

export interface ResourceEvent extends TypeMeta<typeof RESOURCE_EVENT_KIND> {
  metadata: {
    /** Position in the stream, as a decimal string to keep its precision. */
    sequence: string;
    /** When the change was made. */
    occurredAt: string;
    /** When the change was added to the stream. */
    publishedAt: string;
  };
  /** The resource that changed. A namespace has its path as the id. */
  resource: ObjectReference<ResourceEventResourceKind>;
  /**
   * What changed. Servers can add names, so handle ones that aren't listed in
   * ResourceEventChange.
   */
  changes: (ResourceEventChange | (string & Record<never, never>))[];
  /** Who made the change. Absent for background changes. */
  actor?: ObjectReference<'Actor'>;
}

export interface ResourceEventList extends TypeMeta<'ResourceEventList'> {
  metadata: {
    /** Resumes after this page with the same filters. Always present. */
    continue: string;
    /** Newest sequence in the stream when the request ran. */
    head: string;
    /**
     * Whether the page reached the end of the stream in the direction being
     * read. While false there may be more events, even after an empty page.
     */
    caughtUp: boolean;
    /**
     * False when the caller's permissions cover none of the resources that the
     * namespace and resourceId filters select.
     */
    permitted: boolean;
  };
  items: ResourceEvent[];
}

export interface ListResourceEventsParams {
  /**
   * `metadata.continue` from an earlier page. It carries that page's position
   * and filters, so only `limit` can be combined with it.
   */
  continue?: string;
  /** Read oldest first, starting after this sequence. */
  after?: string;
  /** Read oldest first, from `latest` or an RFC 3339 time. */
  from?: string;
  /** Read newest first, below this sequence or from `latest`. */
  before?: string;
  kind?: ResourceEventResourceKind[];
  changes?: ResourceEventChange[];
  namespace?: string;
  /** Resource ids, or paths for namespaces. */
  resourceId?: string[];
  actorId?: string[];
  limit?: number;
}

/** Reads one page of the resource event stream. */
export const listResourceEvents = (
  params?: ListResourceEventsParams,
  config?: AxiosRequestConfig,
) =>
  client.get<ResourceEventList>('/api/v1/resource-events', {
    ...config,
    params,
    // Repeated filters are sent as kind=A&kind=B.
    paramsSerializer: config?.paramsSerializer ?? { indexes: null },
  });

export const resourceEvents = {
  list: listResourceEvents,
};
