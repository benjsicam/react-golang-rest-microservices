import type { InfiniteData } from '@tanstack/react-query'

import type { PageInfo } from './schema'

// The lists of the app load the gateway's cursor-paginated lists a page at a time (TanStack Query's infinite queries).

/** A page of a list, as the gateway answers it: the records and where the next page starts. */
export interface Page<TNode> {
  data: TNode[]
  pageInfo: Pick<PageInfo, 'endCursor' | 'hasNextPage'>
}

/** The cursor after which the next page starts, or undefined after the last page. */
export const nextCursor = <TNode>({ pageInfo }: Page<TNode>): string | undefined => (pageInfo.hasNextPage ? pageInfo.endCursor : undefined)

/** The records of every loaded page of a list. */
export const allNodes = <TNode extends { id: string }>(data: InfiniteData<Page<TNode>> | undefined): TNode[] => {
  const nodes = data?.pages.flatMap((page) => page.data) ?? []
  const lastIndexes = new Map(nodes.map(({ id }, index) => [id, index]))

  // A record added at the end of the loaded pages (see appendNode) comes again on a later page: it shows where that is
  return nodes.filter(({ id }, index) => lastIndexes.get(id) === index)
}

/** Adds a record at the top of a list's first page, unless the list already has it. */
export const prependNode = <TNode extends { id: string }, TPageParam>(data: InfiniteData<Page<TNode>, TPageParam> | undefined, node: TNode): InfiniteData<Page<TNode>, TPageParam> | undefined => {
  if (!data || allNodes(data).some(({ id }) => id === node.id)) return data

  const [first, ...rest] = data.pages

  return { ...data, pages: [{ ...first, data: [node, ...first.data] }, ...rest] }
}

/**
 * Adds a record at the end of the loaded pages, unless the list already has it, so that it shows at once even while
 * older pages are yet to load. If a later page brings it again, the list shows it there (see allNodes).
 */
export const appendNode = <TNode extends { id: string }, TPageParam>(data: InfiniteData<Page<TNode>, TPageParam> | undefined, node: TNode): InfiniteData<Page<TNode>, TPageParam> | undefined => {
  if (!data || allNodes(data).some(({ id }) => id === node.id)) return data

  const last = data.pages[data.pages.length - 1]

  return { ...data, pages: [...data.pages.slice(0, -1), { ...last, data: [...last.data, node] }] }
}
