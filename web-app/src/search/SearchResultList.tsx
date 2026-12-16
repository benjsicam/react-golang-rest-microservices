import type { ReactNode } from 'react'
import { Link } from 'react-router'

import { postPath, userPath } from '../app/routes.constants'
import { excerpt } from '../posts/excerpt'
import { DateTime } from '../ui/DateTime'
import { Highlighted } from './Highlighted'
import type { Highlight, SearchItem } from './search.api'

const highlightOf = (result: SearchItem, field: Highlight['field']): Highlight | undefined => result.highlights.find((highlight) => highlight.field === field)

const Result = ({ result }: { result: SearchItem }) => {
  const { post, comment, user } = result

  if (post) {
    return (
      <article>
        <p className="search-result__kind">Post</p>
        <h2 className="post-list__title">
          <Link to={postPath(post.id)}>
            <Highlighted highlight={highlightOf(result, 'title')} fallback={post.title} />
          </Link>
        </h2>
        <p className="byline">
          {post.author && (
            <>
              <Link to={userPath(post.author.id)}>{post.author.name}</Link>,{' '}
            </>
          )}
          <DateTime value={post.createdAt} />
          {!post.published && <span className="badge">Draft</span>}
        </p>
        <p className="post-list__excerpt">
          <Highlighted highlight={highlightOf(result, 'body')} fallback={excerpt(post.body)} />
        </p>
      </article>
    )
  }

  if (comment) {
    return (
      <article>
        <p className="search-result__kind">
          Comment
          {comment.post && (
            <>
              {' '}
              on <Link to={postPath(comment.post.id)}>{comment.post.title}</Link>
            </>
          )}
        </p>
        <p className="search-result__text">
          <Link to={postPath(comment.postId)}>
            <Highlighted highlight={highlightOf(result, 'text')} fallback={excerpt(comment.text)} />
          </Link>
        </p>
        <p className="byline">
          {comment.author && (
            <>
              <Link to={userPath(comment.author.id)}>{comment.author.name}</Link>,{' '}
            </>
          )}
          <DateTime value={comment.createdAt} />
        </p>
      </article>
    )
  }

  if (user) {
    return (
      <article>
        <p className="search-result__kind">Person</p>
        <h2 className="post-list__title">
          <Link to={userPath(user.id)}>
            <Highlighted highlight={highlightOf(result, 'name')} fallback={user.name} />
          </Link>
        </h2>
        <p className="byline">
          Joined <DateTime value={user.createdAt} />
        </p>
      </article>
    )
  }

  return null
}

export const SearchResultList = ({ results, empty }: { results: SearchItem[]; empty: ReactNode }) => {
  if (results.length === 0) return <div className="empty">{empty}</div>

  return (
    <ol className="post-list">
      {results.map((result) => (
        <li key={result.id} className="post-list__item">
          <Result result={result} />
        </li>
      ))}
    </ol>
  )
}
