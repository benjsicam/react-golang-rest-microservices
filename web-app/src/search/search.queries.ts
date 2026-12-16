import { infiniteQueryOptions } from '@tanstack/react-query'

import { nextCursor } from '../api/pages'
import { fetchSearch, type SearchFilters } from './search.api'

export const SEARCH_QUERY_KEYS = {
  results: (filters: SearchFilters) => ['search', filters] as const
}

/** The results of a search, a page at a time; nothing is asked before there are words to search. */
export const searchQuery = (filters: SearchFilters) =>
  infiniteQueryOptions({
    queryKey: SEARCH_QUERY_KEYS.results(filters),
    queryFn: ({ pageParam }) => fetchSearch(filters, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: nextCursor,
    enabled: filters.q !== ''
  })
