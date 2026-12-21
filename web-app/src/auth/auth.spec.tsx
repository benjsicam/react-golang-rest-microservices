import { screen, waitFor } from '@testing-library/react'
import { describe, expect, it } from 'vitest'

import { ERROR_CODES } from '../api/errors'
import { viewer, page } from '../testing/fixtures'
import { accepted, created, failure, mockApi, noContent, ok } from '../testing/api'
import { renderApp } from '../testing/render'

const signedIn = { getProfile: () => ok(viewer) }
const emptyFeed = { getPosts: () => ok(page([])) }

describe('auth', () => {
  describe('login', () => {
    it('logs in and goes back to the page that asked for it', async () => {
      const { callsOf } = mockApi({ ...emptyFeed, login: () => ok(viewer), getMyPosts: () => ok(page([])) })
      const { user, router } = renderApp('/my-posts')

      await screen.findByRole('heading', { name: 'Log in' })
      await user.type(screen.getByLabelText('Email'), 'jane@example.com')
      await user.type(screen.getByLabelText('Password'), 'correct horse battery')
      await user.click(screen.getByRole('button', { name: 'Log in' }))

      await screen.findByRole('heading', { name: 'Your posts' })
      expect(router.state.location.pathname).toBe('/my-posts')
      expect(callsOf('login')).toEqual([{ body: { email: 'jane@example.com', password: 'correct horse battery' } }])
      expect(screen.getByRole('link', { name: viewer.name })).toBeInTheDocument()
    })

    it('goes back to the part of the page that asked for it', async () => {
      mockApi({ login: () => ok(viewer), getMyPosts: () => ok(page([])) })
      const { user, router } = renderApp('/my-posts?q=draft#latest')

      await user.type(await screen.findByLabelText('Email'), 'jane@example.com')
      await user.type(screen.getByLabelText('Password'), 'correct horse battery')
      await user.click(screen.getByRole('button', { name: 'Log in' }))

      await screen.findByRole('heading', { name: 'Your posts' })
      expect(router.state.location).toMatchObject({ pathname: '/my-posts', search: '?q=draft', hash: '#latest' })
    })

    it('says when the credentials do not match', async () => {
      mockApi({ login: () => failure(ERROR_CODES.BAD_USER_INPUT, 'Unable to login') })
      const { user } = renderApp('/login')

      await user.type(await screen.findByLabelText('Email'), 'jane@example.com')
      await user.type(screen.getByLabelText('Password'), 'wrong password')
      await user.click(screen.getByRole('button', { name: 'Log in' }))

      expect(await screen.findByRole('alert')).toHaveTextContent("That email and password don't match an account.")
    })

    it('shows other errors as they are', async () => {
      mockApi({ login: () => failure(ERROR_CODES.TOO_MANY_REQUESTS, 'Too many attempts. Try again later.') })
      const { user } = renderApp('/login')

      await user.type(await screen.findByLabelText('Email'), 'jane@example.com')
      await user.type(screen.getByLabelText('Password'), 'wrong password')
      await user.click(screen.getByRole('button', { name: 'Log in' }))

      expect(await screen.findByRole('alert')).toHaveTextContent('Too many attempts. Try again later.')
    })

    it('sends a signed-in user home', async () => {
      mockApi({ ...signedIn, ...emptyFeed })
      const { router } = renderApp('/login')

      await screen.findByRole('heading', { name: 'Latest posts' })
      expect(router.state.location.pathname).toBe('/')
    })
  })

  it('signs up, logs in and goes home', async () => {
    const { callsOf } = mockApi({ ...emptyFeed, signup: () => created(viewer), login: () => ok(viewer) })
    const { user, router } = renderApp('/signup')

    await user.type(await screen.findByLabelText('Name'), 'Jane Writer')
    await user.type(screen.getByLabelText('Email'), 'jane@example.com')
    await user.type(screen.getByLabelText('Password'), 'correct horse battery')
    await user.type(screen.getByLabelText('Age'), '30')
    await user.click(screen.getByRole('button', { name: 'Create account' }))

    await screen.findByRole('link', { name: viewer.name })
    expect(router.state.location.pathname).toBe('/')
    expect(callsOf('signup')).toEqual([{ body: { name: 'Jane Writer', email: 'jane@example.com', password: 'correct horse battery', age: 30 } }])
    expect(callsOf('login')).toHaveLength(1)
  })

  it('logs in with the credentials the account was created with, even if the form changed meanwhile', async () => {
    let answerSignup = () => {}
    const signedUp = new Promise<void>((resolve) => (answerSignup = resolve))
    const { callsOf } = mockApi({ ...emptyFeed, signup: async () => (await signedUp, created(viewer)), login: () => ok(viewer) })
    const { user } = renderApp('/signup')

    await user.type(await screen.findByLabelText('Name'), 'Jane Writer')
    await user.type(screen.getByLabelText('Email'), 'jane@example.com')
    await user.type(screen.getByLabelText('Password'), 'correct horse battery')
    await user.click(screen.getByRole('button', { name: 'Create account' }))
    await waitFor(() => expect(callsOf('signup')).toHaveLength(1))
    await user.type(screen.getByLabelText('Email'), '.uk')
    answerSignup()

    await screen.findByRole('link', { name: viewer.name })
    expect(callsOf('login')).toEqual([{ body: { email: 'jane@example.com', password: 'correct horse battery' } }])
  })

  it('sends a new user to log in when logging in after signing up fails', async () => {
    mockApi({ signup: () => created(viewer), login: () => failure(ERROR_CODES.TOO_MANY_REQUESTS, 'Too many attempts. Try again later.') })
    const { user, router } = renderApp('/signup')

    await user.type(await screen.findByLabelText('Name'), 'Jane Writer')
    await user.type(screen.getByLabelText('Email'), 'jane@example.com')
    await user.type(screen.getByLabelText('Password'), 'correct horse battery')
    await user.click(screen.getByRole('button', { name: 'Create account' }))

    expect(await screen.findByText('Your account is ready. Log in with it to start.')).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/login')
  })

  it('signs up without an age, and shows why it could not', async () => {
    const { callsOf } = mockApi({ signup: () => failure(ERROR_CODES.BAD_USER_INPUT, 'Email taken') })
    const { user } = renderApp('/signup')

    await user.type(await screen.findByLabelText('Name'), 'Jane Writer')
    await user.type(screen.getByLabelText('Email'), 'jane@example.com')
    await user.type(screen.getByLabelText('Password'), 'correct horse battery')
    await user.click(screen.getByRole('button', { name: 'Create account' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('Email taken')
    expect(callsOf('signup')[0].body.age).toBeNull()
  })

  it('sends a password over the limit whole, for the gateway to refuse, rather than cutting it short', async () => {
    const long = 'a'.repeat(80)
    const { callsOf } = mockApi({ signup: () => failure(ERROR_CODES.BAD_USER_INPUT, 'Password must be at most 72 bytes.') })
    const { user } = renderApp('/signup')

    await user.type(await screen.findByLabelText('Name'), 'Jane Writer')
    await user.type(screen.getByLabelText('Email'), 'jane@example.com')
    await user.type(screen.getByLabelText('Password'), long)
    await user.click(screen.getByRole('button', { name: 'Create account' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('Password must be at most 72 bytes.')
    expect(callsOf('signup')[0].body.password).toBe(long)
  })

  it('sends a signed-in user away from signing up', async () => {
    mockApi({ ...signedIn, ...emptyFeed })
    const { router } = renderApp('/signup')

    await screen.findByRole('heading', { name: 'Latest posts' })
    expect(router.state.location.pathname).toBe('/')
  })

  it('logs out', async () => {
    const { callsOf } = mockApi({ ...signedIn, ...emptyFeed, logout: () => noContent() })
    const { user } = renderApp('/')

    await user.click(await screen.findByRole('button', { name: 'Log out' }))

    await screen.findByRole('link', { name: 'Log in' })
    expect(callsOf('logout')).toHaveLength(1)
  })

  it('logs out from a private page to the home page', async () => {
    mockApi({ ...signedIn, ...emptyFeed, logout: () => noContent(), getMyPosts: () => ok(page([])) })
    const { user, router } = renderApp('/my-posts')

    await screen.findByRole('heading', { name: 'Your posts' })
    await user.click(screen.getByRole('button', { name: 'Log out' }))

    await screen.findByRole('link', { name: 'Log in' })
    expect(router.state.location.pathname).toBe('/')
  })

  it('stays signed in when logging out fails', async () => {
    mockApi({ ...signedIn, ...emptyFeed, logout: () => failure(ERROR_CODES.TOO_MANY_REQUESTS, 'Too many attempts. Try again later.') })
    const { user } = renderApp('/')

    await user.click(await screen.findByRole('button', { name: 'Log out' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('Too many attempts. Try again later.')
    expect(screen.getByRole('link', { name: viewer.name })).toBeInTheDocument()
  })

  it('does not ask to log in again when it cannot tell who is signed in', async () => {
    let reachable = false
    mockApi({ getProfile: () => (reachable ? ok(viewer) : failure(ERROR_CODES.BAD_REQUEST, 'Bad request')), getMyPosts: () => ok(page([])) })
    const { user, router } = renderApp('/my-posts')

    expect(await screen.findByRole('alert')).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/my-posts')

    reachable = true
    await user.click(screen.getByRole('button', { name: 'Try again' }))

    expect(await screen.findByRole('heading', { name: 'Your posts' })).toBeInTheDocument()
  })

  it('shows a signed-out user as such once their session ends', async () => {
    mockApi({ ...signedIn, getMyPosts: () => failure(ERROR_CODES.UNAUTHENTICATED, 'Unauthorized') })
    renderApp('/my-posts')

    expect(await screen.findByRole('heading', { name: 'Log in' })).toBeInTheDocument()
  })

  it('mails a password reset link', async () => {
    const { callsOf } = mockApi({ forgotPassword: () => accepted() })
    const { user } = renderApp('/forgot-password')

    await user.type(await screen.findByLabelText('Email'), 'jane@example.com')
    await user.click(screen.getByRole('button', { name: 'Send reset link' }))

    expect(await screen.findByRole('status')).toHaveTextContent('If jane@example.com has an account, a reset link is on its way.')
    expect(callsOf('forgotPassword')).toEqual([{ body: { email: 'jane@example.com' } }])
  })

  describe('reset password', () => {
    it('sets a new password with the token of the link', async () => {
      const { callsOf } = mockApi({ resetPassword: () => noContent() })
      const { user } = renderApp('/reset-password?token=reset-token')

      await user.type(await screen.findByLabelText('New password'), 'a whole new password')
      await user.type(screen.getByLabelText('Confirm new password'), 'a whole new password')
      await user.click(screen.getByRole('button', { name: 'Set new password' }))

      expect(await screen.findByRole('status')).toHaveTextContent('Your password is changed.')
      expect(callsOf('resetPassword')).toEqual([{ body: { token: 'reset-token', newPassword: 'a whole new password', confirmPassword: 'a whole new password' } }])
    })

    it('says when the passwords differ', async () => {
      mockApi()
      const { user } = renderApp('/reset-password?token=reset-token')

      await user.type(await screen.findByLabelText('New password'), 'a whole new password')
      await user.type(screen.getByLabelText('Confirm new password'), 'another password')

      expect(screen.getByText('The passwords differ.')).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Set new password' })).toBeDisabled()
    })

    it('shows why a link does not work', async () => {
      mockApi({ resetPassword: () => failure(ERROR_CODES.BAD_USER_INPUT, 'This password reset link is invalid or has expired.') })
      const { user } = renderApp('/reset-password?token=used-token')

      await user.type(await screen.findByLabelText('New password'), 'a whole new password')
      await user.type(screen.getByLabelText('Confirm new password'), 'a whole new password')
      await user.click(screen.getByRole('button', { name: 'Set new password' }))

      expect(await screen.findByRole('alert')).toHaveTextContent('This password reset link is invalid or has expired.')
    })

    it('asks for a new link when the token is missing', async () => {
      mockApi()
      renderApp('/reset-password')

      expect(await screen.findByRole('alert')).toHaveTextContent('This link has no reset token.')
      await waitFor(() => expect(document.title).toBe('Choose a new password | REST Blog'))
    })
  })
})
