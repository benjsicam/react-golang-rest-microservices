import { Fragment } from 'react'

import type { Highlight } from './search.api'

/**
 * A field's text with what the search matched marked, or fallback when the search matched nothing in it. The text
 * between the matches stays plain text, not an element of its own, so that the spaces around a match are part of the
 * accessible name of a link that holds it.
 */
export const Highlighted = ({ highlight, fallback }: { highlight?: Highlight; fallback: string }) => {
  if (!highlight) return <>{fallback}</>

  return <>{highlight.parts.map((part, index) => (part.match ? <mark key={index}>{part.text}</mark> : <Fragment key={index}>{part.text}</Fragment>))}</>
}
