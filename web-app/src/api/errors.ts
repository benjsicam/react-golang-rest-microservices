import type { ErrorBody, ErrorCode } from './schema'

/** The `code` of the errors the gateway answers with (see internal/gateway/errors.go). */
export const ERROR_CODES = {
  BAD_REQUEST: 'BAD_REQUEST',
  BAD_USER_INPUT: 'BAD_USER_INPUT',
  CONFLICT: 'CONFLICT',
  FORBIDDEN: 'FORBIDDEN',
  INTERNAL_SERVER_ERROR: 'INTERNAL_SERVER_ERROR',
  NOT_FOUND: 'NOT_FOUND',
  SERVICE_UNAVAILABLE: 'SERVICE_UNAVAILABLE',
  TOO_MANY_REQUESTS: 'TOO_MANY_REQUESTS',
  UNAUTHENTICATED: 'UNAUTHENTICATED'
} as const satisfies Record<string, ErrorCode>

/** What the web app says when the gateway's own message would not help the user. */
export const ERROR_MESSAGES = {
  NETWORK: 'Unable to reach the server. Check your connection and try again.',
  UNEXPECTED: 'Something went wrong on our side. Try again in a moment.',
  UNEXPECTED_WITH_ID: (requestId: string): string => `Something went wrong on our side. Try again in a moment, or quote request ${requestId} when you report it.`
} as const

const isErrorBody = (body: unknown): body is ErrorBody => typeof body === 'object' && body !== null && typeof (body as ErrorBody).code === 'string'

/**
 * A failed API request: the HTTP status and the error body the gateway answered with. With no status, the gateway
 * could not be reached; with a status but no body, something else answered (a proxy's error page, say).
 */
export class ApiRequestError extends Error {
  readonly body?: ErrorBody

  constructor(
    readonly status?: number,
    body?: unknown
  ) {
    const errorBody = isErrorBody(body) ? body : undefined

    super([errorBody?.message ?? ERROR_MESSAGES.UNEXPECTED].flat().join(' '))
    this.name = ApiRequestError.name
    this.body = errorBody
  }

  get code(): ErrorCode | undefined {
    return this.body?.code
  }

  get requestId(): string | undefined {
    return this.body?.requestId
  }
}

export const hasErrorCode = (error: unknown, code: ErrorCode): boolean => error instanceof ApiRequestError && error.code === code

export const isUnauthenticated = (error: unknown): boolean => hasErrorCode(error, ERROR_CODES.UNAUTHENTICATED)

/** The codes whose messages are written for the user, and shown as they are. Other errors get a message of ours. */
const USER_FACING_CODES = new Set<string>([
  ERROR_CODES.BAD_USER_INPUT,
  ERROR_CODES.CONFLICT,
  ERROR_CODES.FORBIDDEN,
  ERROR_CODES.NOT_FOUND,
  ERROR_CODES.SERVICE_UNAVAILABLE,
  ERROR_CODES.TOO_MANY_REQUESTS
])

/** The sentence to show the user for an error. */
export const errorMessage = (error: unknown): string => {
  if (!(error instanceof ApiRequestError) || error.status === undefined) return ERROR_MESSAGES.NETWORK

  if (error.code && USER_FACING_CODES.has(error.code)) return error.message

  return error.requestId ? ERROR_MESSAGES.UNEXPECTED_WITH_ID(error.requestId) : ERROR_MESSAGES.UNEXPECTED
}
