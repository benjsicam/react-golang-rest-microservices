import { api, request } from '../api/client'
import type { Page } from '../api/pages'
import type { Schemas } from '../api/schema'

export type SearchResult = Schemas['SearchResult']
export type SearchType = Schemas['SearchType']
export type SearchSort = Schemas['SearchSort']
export type Highlight = Schemas['Highlight']

/** A search: its words, the kinds of record it is limited to (none: every kind), and the order of the results. */
export interface SearchFilters {
  q: string
  types: SearchType[]
  sort: SearchSort
}

/** A result, with the id the lists key it by: its type and its record's id. */
export type SearchItem = SearchResult & { id: string }

/** A page of results, and how many there are in all. */
export interface SearchResults extends Page<SearchItem> {
  totalCount: number
}

/** How many results a page loads. */
export const SEARCH_PAGE_SIZE = 10

const recordId = ({ type, post, comment, user }: SearchResult): string => `${type}:${(post ?? comment ?? user)?.id ?? ''}`

export const fetchSearch = async ({ q, types, sort }: SearchFilters, after?: string): Promise<SearchResults> => {
  const page = await request(() => api.GET('/search', { params: { query: { q, type: types.length > 0 ? types : undefined, sort, first: SEARCH_PAGE_SIZE, after } } }))

  return { ...page, data: page.data.map((result) => ({ ...result, id: recordId(result) })) }
}
