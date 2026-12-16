import { vi } from 'vitest'

import openApi from '../../../api/openapi.json'
import { API_PATH } from '../api/api.constants'
import { ERROR_CODES } from '../api/errors'
import type { ErrorCode } from '../api/schema'

/** What a handler answers: a status, and a body unless there is none. */
export interface Result {
  status: number
  body?: unknown
}

/**
 * A request as a handler sees it: its path parameters, its query parameters (`where` and `orderBy` parsed, `first`
 * and `last` as numbers) and its JSON body, if any.
 */
export type Call = Record<string, any>

type Handler = (call: Call) => Result | Promise<Result>

/** An operation of the gateway's OpenAPI document, by its operationId (the gateway's method name): getPosts, login, ... */
export type OperationId = string

const STATUSES: Record<ErrorCode, number> = {
  BAD_REQUEST: 400,
  BAD_USER_INPUT: 400,
  CONFLICT: 409,
  FORBIDDEN: 403,
  INTERNAL_SERVER_ERROR: 500,
  METHOD_NOT_ALLOWED: 405,
  NOT_FOUND: 404,
  PAYLOAD_TOO_LARGE: 413,
  SERVICE_UNAVAILABLE: 503,
  TOO_MANY_REQUESTS: 429,
  UNAUTHENTICATED: 401,
  UNSUPPORTED_MEDIA_TYPE: 415
}

export const ok = (body: unknown, status = 200): Result => ({ status, body })

export const created = (body: unknown): Result => ok(body, 201)

export const noContent = (): Result => ({ status: 204 })

export const accepted = (): Result => ({ status: 202 })

export const failure = (code: ErrorCode, message: string = code, extra: Record<string, unknown> = {}): Result => ({
  status: STATUSES[code],
  body: { statusCode: STATUSES[code], code, message, ...extra }
})

interface Route {
  method: string
  pattern: RegExp
  operationId: OperationId
}

/** The routes of the OpenAPI document, those without path parameters first (`/posts/count` before `/posts/{id}`). */
const ROUTES: Route[] = Object.entries(openApi.paths)
  .flatMap(([path, operations]) =>
    Object.entries(operations as Record<string, { operationId: OperationId }>).map(([method, { operationId }]) => ({
      method: method.toUpperCase(),
      pattern: new RegExp(`^${path.replace(/\{(\w+)\}/g, '(?<$1>[^/]+)')}$`),
      operationId
    }))
  )
  .sort((a, b) => a.pattern.source.split('(?<').length - b.pattern.source.split('(?<').length)

const JSON_PARAMS = new Set(['where', 'orderBy'])
const NUMBER_PARAMS = new Set(['first', 'last'])

const parseQuery = (params: URLSearchParams): Call =>
  Object.fromEntries(
    [...new Set(params.keys())].map((key) => {
      const values = params.getAll(key)

      if (JSON_PARAMS.has(key)) return [key, JSON.parse(values[0])]
      if (NUMBER_PARAMS.has(key)) return [key, Number(values[0])]

      return [key, values.length > 1 ? values : values[0]]
    })
  )

/**
 * Answers the app's API requests (fetch) with the handler of each operation, by its operationId in the gateway's
 * OpenAPI document, so a request to an undocumented route fails the test. No one is signed in unless getProfile is
 * handled. The handlers can be changed during a test; the calls are recorded.
 */
export const mockApi = (initialHandlers: Partial<Record<OperationId, Handler>> = {}) => {
  const handlers: Partial<Record<OperationId, Handler>> = {
    getProfile: () => failure(ERROR_CODES.UNAUTHENTICATED, 'Unauthorized'),
    refresh: () => failure(ERROR_CODES.UNAUTHENTICATED, 'Unauthorized'),
    ...initialHandlers
  }
  const calls: { operationId: OperationId; call: Call; request: Request }[] = []

  const fetchMock = vi.fn(async (request: Request) => {
    const url = new URL(request.url)
    const path = url.pathname.slice(API_PATH.length)
    const route = ROUTES.find(({ method, pattern }) => method === request.method && pattern.test(path))

    if (!route) throw new Error(`No route of the OpenAPI document for ${request.method} ${path}`)

    const text = await request.clone().text()
    const call: Call = { ...route.pattern.exec(path)?.groups, ...parseQuery(url.searchParams), ...(text && { body: JSON.parse(text) }) }
    const handler = handlers[route.operationId]

    calls.push({ operationId: route.operationId, call, request })

    if (!handler) throw new Error(`No API mock for ${route.operationId}`)

    const { status, body } = await handler(call)

    return body === undefined ? new Response(null, { status }) : new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } })
  })

  vi.stubGlobal('fetch', fetchMock)

  return {
    handlers,
    /** The requests, as fetch got them */
    requests: () => calls.map(({ request }) => request),
    /** The calls of an operation */
    callsOf: (operationId: OperationId) => calls.filter((entry) => entry.operationId === operationId).map(({ call }) => call)
  }
}
