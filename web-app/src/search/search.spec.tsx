import { act, screen, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'

import { ERROR_CODES } from '../api/errors'
import { failure, mockApi, ok } from '../testing/api'
import { CREATED_AT, comment, otherUser, post } from '../testing/fixtures'
import { renderApp } from '../testing/render'
import { SEARCH_MAX_LENGTH } from '../app/limits.constants'

const highlight = (field: string, ...parts: [string, boolean][]) => ({ field, parts: parts.map(([text, match]) => ({ text, match })) })

/** A page of search results, as the gateway answers it. */
const results = (data: unknown[], { totalCount = data.length, hasNextPage = false, endCursor = 'cursor' } = {}) => ({
  data,
  totalCount,
  pageInfo: { startCursor: 'start', endCursor, hasNextPage, hasPreviousPage: false }
})

const postResult = {
  type: 'post',
  score: 3.2,
  cursor: 'c1',
  highlights: [highlight('title', ['Learning ', false], ['OpenSearch', true]), highlight('body', ['A tour of ', false], ['search', true])],
  post: post('p1', { title: 'Learning OpenSearch', body: 'A tour of search' })
}

const commentResult = {
  type: 'comment',
  score: 2.1,
  cursor: 'c2',
  highlights: [highlight('text', ['Great ', false], ['search', true], [' intro', false])],
  comment: { ...comment('c1', { text: 'Great search intro', postId: 'p9' }), post: post('p9', { title: 'Search basics' }) }
}

const userResult = {
  type: 'user',
  score: 1.4,
  cursor: 'c3',
  highlights: [highlight('name', ['Rafa ', false], ['Reader', true])],
  user: otherUser
}

describe('search', () => {
  it('finds posts, comments and people, with what matched marked, and loads more', async () => {
    const { callsOf } = mockApi({
      search: ({ after }) => (after ? ok(results([userResult], { totalCount: 3 })) : ok(results([postResult, commentResult], { totalCount: 3, hasNextPage: true, endCursor: 'c2' })))
    })
    const { user, router } = renderApp('/search')

    expect(screen.getByText(/typos forgiven/)).toBeInTheDocument()

    await user.type(screen.getByRole('searchbox', { name: 'Search posts, comments and people' }), ' search ')
    await user.click(screen.getByRole('button', { name: 'Search' }))

    expect(await screen.findByRole('status')).toHaveTextContent('3 results for “search”')
    expect(router.state.location.search).toBe('?q=search')

    const title = screen.getByRole('link', { name: 'Learning OpenSearch' })
    expect(title).toHaveAttribute('href', '/posts/p1')
    expect(within(title).getByText('OpenSearch').tagName).toBe('MARK')

    const commented = screen.getByRole('link', { name: 'Search basics' }).closest('article') as HTMLElement
    expect(within(commented).getByText('search').tagName).toBe('MARK')
    expect(within(commented).getByRole('link', { name: 'Great search intro' })).toHaveAttribute('href', '/posts/p9')
    expect(within(commented).getByRole('link', { name: otherUser.name })).toHaveAttribute('href', `/users/${otherUser.id}`)

    await user.click(screen.getByRole('button', { name: 'Show more results' }))

    expect(await screen.findByText('Person')).toBeInTheDocument()
    expect(screen.getAllByRole('listitem')).toHaveLength(3)
    expect(callsOf('search')).toEqual([
      { q: 'search', sort: 'relevance', first: 10 },
      { q: 'search', sort: 'relevance', first: 10, after: 'c2' }
    ])
  })

  it('limits the search to kinds of record and orders it by date', async () => {
    const { callsOf } = mockApi({ search: () => ok(results([])) })
    const { user, router } = renderApp('/search?q=go')

    expect(await screen.findByText('Nothing matches “go”. Try other words, or fewer of them.')).toBeInTheDocument()

    await user.click(screen.getByRole('checkbox', { name: 'Posts' }))
    await user.click(screen.getByRole('checkbox', { name: 'People' }))
    await user.selectOptions(screen.getByRole('combobox', { name: 'Order' }), 'Newest')

    await screen.findByText('Nothing matches “go”. Try other words, or fewer of them.')
    expect(router.state.location.search).toBe('?q=go&type=post%2Cuser&sort=newest')
    expect(callsOf('search').at(-1)).toEqual({ q: 'go', type: ['post', 'user'], sort: 'newest', first: 10 })
  })

  it('shows the words of the search that Back brings', async () => {
    mockApi({ search: () => ok(results([])) })
    const { user, router } = renderApp('/search?q=first')
    const searchbox = () => screen.getByRole('searchbox', { name: 'Search posts, comments and people' })

    await screen.findByText('Nothing matches “first”. Try other words, or fewer of them.')
    await user.clear(searchbox())
    await user.type(searchbox(), 'second')
    await user.click(screen.getByRole('button', { name: 'Search' }))
    await screen.findByText('Nothing matches “second”. Try other words, or fewer of them.')

    await act(() => router.navigate(-1))

    expect(await screen.findByText('Nothing matches “first”. Try other words, or fewer of them.')).toBeInTheDocument()
    expect(searchbox()).toHaveValue('first')
  })

  it('keeps a query within the gateway’s limit', () => {
    mockApi()
    renderApp('/search')

    expect(screen.getByRole('searchbox', { name: 'Search posts, comments and people' })).toHaveAttribute('maxLength', String(SEARCH_MAX_LENGTH))
  })

  it('says when search is down', async () => {
    mockApi({ search: () => failure(ERROR_CODES.SERVICE_UNAVAILABLE, 'Search is unavailable right now. Try again in a moment.') })
    renderApp('/search?q=go')

    expect(await screen.findByRole('alert')).toHaveTextContent('Search is unavailable right now. Try again in a moment.')
  })

  it('shows a draft as one', async () => {
    mockApi({ search: () => ok(results([{ ...postResult, post: post('p2', { title: 'Plans', published: false, createdAt: CREATED_AT }) }])) })
    renderApp('/search?q=plans')

    expect(await screen.findByText('Draft')).toBeInTheDocument()
  })
})
