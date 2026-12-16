import { useId, useState, type FormEvent } from 'react'
import { useInfiniteQuery } from '@tanstack/react-query'
import { useSearchParams } from 'react-router'

import { SEARCH_MAX_LENGTH } from '../app/limits.constants'
import { SEARCH_PARAMS } from '../app/routes.constants'
import { allNodes } from '../api/pages'
import { Button } from '../ui/Button'
import { ErrorMessage, Loading } from '../ui/Feedback'
import { LoadMore } from '../ui/LoadMore'
import { useDocumentTitle } from '../ui/use-document-title'
import type { SearchFilters, SearchResults, SearchSort, SearchType } from './search.api'
import { searchQuery } from './search.queries'
import { SearchResultList } from './SearchResultList'

/** The kinds of record a search can be limited to, as the form names them. */
const SEARCH_TYPE_LABELS: Record<SearchType, string> = { post: 'Posts', comment: 'Comments', user: 'People' }

const SEARCH_TYPES = Object.keys(SEARCH_TYPE_LABELS) as SearchType[]

const SORTS: Record<SearchSort, string> = { relevance: 'Best match', newest: 'Newest' }

const isSearchType = (value: string): value is SearchType => (SEARCH_TYPES as string[]).includes(value)

/** A search as the page's address holds it: ?q=…&type=post,comment&sort=newest. */
const filtersOf = (params: URLSearchParams): SearchFilters => ({
  q: (params.get(SEARCH_PARAMS.QUERY) ?? '').trim(),
  types: (params.get(SEARCH_PARAMS.TYPE) ?? '').split(',').filter(isSearchType),
  sort: params.get(SEARCH_PARAMS.SORT) === 'newest' ? 'newest' : 'relevance'
})

const paramsOf = ({ q, types, sort }: SearchFilters): Record<string, string> => ({
  ...(q && { [SEARCH_PARAMS.QUERY]: q }),
  ...(types.length > 0 && { [SEARCH_PARAMS.TYPE]: types.join(',') }),
  ...(sort !== 'relevance' && { [SEARCH_PARAMS.SORT]: sort })
})

const total = (count: number): string => (count === 1 ? '1 result' : `${count.toLocaleString()} results`)

/** Searches posts, comments and people by name, as the user types it: words, "a phrase", -left out. */
export const SearchPage = () => {
  const [searchParams, setSearchParams] = useSearchParams()
  const filters = filtersOf(searchParams)
  const [text, setText] = useState(filters.q)
  const inputId = useId()
  const sortId = useId()
  const results = useInfiniteQuery(searchQuery(filters))

  useDocumentTitle(filters.q ? `Search: ${filters.q}` : 'Search')

  const apply = (change: Partial<SearchFilters>) => setSearchParams(paramsOf({ ...filters, ...change }))

  const submit = (event: FormEvent) => {
    event.preventDefault()
    apply({ q: text.trim() })
  }

  const toggle = (type: SearchType) => apply({ types: filters.types.includes(type) ? filters.types.filter((other) => other !== type) : [...filters.types, type] })

  const firstPage: SearchResults | undefined = results.data?.pages[0]

  return (
    <section>
      <header className="page-header page-header--stacked">
        <h1 className="page-title">Search</h1>
        <form className="search search--wide" role="search" onSubmit={submit}>
          <label className="visually-hidden" htmlFor={inputId}>
            Search posts, comments and people
          </label>
          <input
            id={inputId}
            className="field__input"
            type="search"
            placeholder="Search posts, comments and people"
            maxLength={SEARCH_MAX_LENGTH}
            value={text}
            onChange={(event) => setText(event.target.value)}
          />
          <Button type="submit">Search</Button>
        </form>
        <div className="search-filters">
          <fieldset className="search-filters__types">
            <legend className="visually-hidden">Only</legend>
            {SEARCH_TYPES.map((type) => (
              <label key={type} className="search-filters__type">
                <input type="checkbox" checked={filters.types.includes(type)} onChange={() => toggle(type)} /> {SEARCH_TYPE_LABELS[type]}
              </label>
            ))}
          </fieldset>
          <label className="search-filters__sort" htmlFor={sortId}>
            Order{' '}
            <select id={sortId} value={filters.sort} onChange={(event) => apply({ sort: event.target.value as SearchSort })}>
              {Object.entries(SORTS).map(([sort, label]) => (
                <option key={sort} value={sort}>
                  {label}
                </option>
              ))}
            </select>
          </label>
        </div>
      </header>

      {!filters.q ? (
        <p className="field__hint">Find words with typos forgiven, &quot;an exact phrase&quot;, or leave a word out with -word.</p>
      ) : results.isPending ? (
        <Loading label="Searching…" />
      ) : !results.data ? (
        <ErrorMessage error={results.error} />
      ) : (
        <>
          <p className="search-total" role="status">
            {total(firstPage?.totalCount ?? 0)} for “{filters.q}”
          </p>
          <SearchResultList results={allNodes(results.data)} empty={<p>Nothing matches “{filters.q}”. Try other words, or fewer of them.</p>} />
          <LoadMore
            label="Show more results"
            hasNextPage={results.hasNextPage}
            isFetchingNextPage={results.isFetchingNextPage}
            fetchNextPage={results.fetchNextPage}
            error={results.isFetchNextPageError ? results.error : null}
          />
        </>
      )}
    </section>
  )
}
