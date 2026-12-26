package iface

// ResourceEventsPublishedChannel is the Redis pub/sub channel the resource
// change relay publishes on after it commits new resource events. The message
// is empty: it only tells readers to look at the stream again, and it can be
// lost, so they must also poll.
const ResourceEventsPublishedChannel = "resource_events:published"
