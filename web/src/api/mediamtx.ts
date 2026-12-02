import { queryOptions } from '@tanstack/react-query'
import createClient from 'openapi-fetch'

import type { components, paths } from './mediamtx-openapi'

/** MediaMTX API schemas at the pinned version, generated from spec/mediamtx/openapi.yaml. */
export type MediaMTX = components['schemas']

/**
 * Typed client for the MediaMTX API as proxied by the sidecar.
 * Paths are MediaMTX's own, e.g. `client.GET('/v3/paths/list')`.
 */
export function createMediaMTXClient(baseUrl = `${location.origin}/api/mtx`) {
  return createClient<paths>({ baseUrl })
}

/**
 * A path's readers (MediaMTX 1.22 deprecates the path's own readers array, which the event stream drops). Keyed by
 * the live readerCount, so the list loads again when the count changes rather than on a timer.
 */
export const pathReadersQuery = (path: string, readerCount: number) =>
  queryOptions({
    queryKey: ['mediamtx', 'pathReaders', path, readerCount],
    queryFn: async ({ signal }) => {
      const { data } = await createMediaMTXClient().GET('/v3/paths/readers/list', {
        params: { query: { path, itemsPerPage: 100 } },
        signal,
      })
      if (data === undefined) throw new Error('MediaMTX did not list the readers.')
      return data
    },
    enabled: readerCount > 0,
  })
