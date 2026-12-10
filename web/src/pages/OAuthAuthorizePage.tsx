import { useEffect, useMemo, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { Navigate, useLocation } from 'react-router-dom'
import { useTranslation, Trans } from 'react-i18next'
import { useQuery } from '@tanstack/react-query'
import { isAxiosError } from 'axios'
import { AlertTriangle, ArrowLeft, Laptop, RotateCw, ShieldCheck } from 'lucide-react'
import { useAuth } from '@/contexts/AuthContext'
import { Button } from '@/components/ui/Button'
import { Spinner } from '@/components/ui/Spinner'
import { PoweredByFooter } from '@/components/PoweredByFooter'
import { getConsentInfo, isConsentRedirect, submitConsent } from '@/api/oauth'
import type { AuthorizeDecision, ConsentInfo, ConsentRedirect } from '@/api/oauth'
import { getLocalizedError } from '@/utils/apiError'
import {
  followsErrorRedirectAutomatically,
  isIncompleteRequest,
  readAuthorizeRequest,
} from '@/utils/authorizeRequest'
import { isHttpUrl, withNext } from '@/utils/safeNext'

// The consent page of Taskwondo's OAuth authorization server
// (docs/specs/oauth.md, "Authorization endpoint and consent page", and
// docs/specs/remote_mcp.md, "The consent page for connectors").
//
// Rules this page keeps:
// - Every query parameter is untrusted. They are forwarded to the API as they
//   are and never rendered; what the user reads comes from the API.
// - The only URL the page ever navigates to is the API's `redirect_to`, and
//   only when it is http(s). Nothing is built from `redirect_uri` here.
// - A step-2 error is followed automatically only for first-party apps and
//   loopback redirects. A connector's off-site redirect waits for a click, so
//   a self-registered client can't turn this page into an open redirector.
// - The decision names the account the page showed; if another tab signed in
//   as someone else meanwhile, the server refuses instead of granting them.
// - Consent is always asked, first-party apps included.

const PASSWORD_CHANGE_REQUIRED = 'oauth_password_change_required'
const SERVER_DISABLED = 'oauth_server_disabled'
const ACCOUNT_CHANGED = 'oauth_account_changed'

/** The API's `error_key` and HTTP status, when the error came from the API. */
function apiFailure(err: unknown): { status?: number; key?: string } {
  if (!isAxiosError<{ error?: { error_key?: string } }>(err)) return {}
  return { status: err.response?.status, key: err.response?.data?.error?.error_key }
}

/**
 * Self-closing slots for `<Trans>`. Untrusted values (a connector's
 * self-declared name, its host) are passed as props of a component, never as
 * `values`: Trans interpolates `values` into the string before parsing it for
 * tags, so a name like `<bold>…` would otherwise be read as markup.
 */
function Emphasis({ text, mono = false }: { text: string; mono?: boolean }) {
  return (
    <strong className={`font-semibold text-gray-900 dark:text-gray-100 break-all ${mono ? 'font-mono' : ''}`}>
      {text}
    </strong>
  )
}

function ConsentLayout({ children }: { children: ReactNode }) {
  return (
    <div className="min-h-screen flex flex-col bg-gray-50 dark:bg-gray-900 px-4">
      <div className="flex-1 flex items-center justify-center py-8">
        <div className="max-w-md w-full">{children}</div>
      </div>
      <PoweredByFooter />
    </div>
  )
}

function ConsentCard({ children }: { children: ReactNode }) {
  return (
    <div className="bg-white dark:bg-gray-800 rounded-lg shadow-sm border border-gray-200 dark:border-gray-700 p-6 sm:p-8">
      {children}
    </div>
  )
}

/** A full-page message with no way forward but starting over from the app. */
function ConsentNotice({ title, message }: { title: string; message: string }) {
  return (
    <ConsentLayout>
      <ConsentCard>
        <h1 className="text-xl font-bold text-gray-900 dark:text-gray-100 mb-3 text-center">{title}</h1>
        <p role="alert" className="text-sm text-gray-600 dark:text-gray-400 text-center">
          {message}
        </p>
      </ConsentCard>
    </ConsentLayout>
  )
}

/** The host to name on the "Return to" button: the server's, else the URL's. */
function errorRedirectHost(redirect: ConsentRedirect): string {
  if (redirect.redirect_host) return redirect.redirect_host
  try {
    return new URL(redirect.redirect_to).host
  } catch {
    return ''
  }
}

/**
 * A connector's request failed a check that is reported back to the app
 * (scope, resource, PKCE…). Its redirect is some site on the internet, so the
 * user is told where it goes and decides whether to go back there.
 */
function ConnectorErrorNotice({ redirect }: { redirect: ConsentRedirect }) {
  const { t } = useTranslation()
  const host = errorRedirectHost(redirect)
  return (
    <ConsentLayout>
      <ConsentCard>
        <h1 className="text-xl font-bold text-gray-900 dark:text-gray-100 mb-3 text-center">
          {t('oauthAuthorize.errorTitle')}
        </h1>
        <p role="alert" className="text-sm text-gray-600 dark:text-gray-400 text-center" data-testid="oauth-consent-redirect-error">
          <Trans i18nKey="oauthAuthorize.connectorRequestError" components={{ host: <Emphasis text={host} mono /> }} />
        </p>
        <p className="mt-2 text-xs text-gray-500 dark:text-gray-400 text-center font-mono break-all">
          {t('oauthAuthorize.errorCode', { code: redirect.redirect_error })}
        </p>
        <div className="mt-6 flex justify-center">
          <Button
            variant="secondary"
            onClick={() => window.location.assign(redirect.redirect_to)}
            data-testid="oauth-consent-return-button"
          >
            <ArrowLeft className="h-4 w-4 mr-2" aria-hidden="true" />
            <span className="break-all">{t('oauthAuthorize.returnToHost', { host })}</span>
          </Button>
        </div>
      </ConsentCard>
    </ConsentLayout>
  )
}

function Waiting({ message }: { message?: string }) {
  return (
    <ConsentLayout>
      <div className="flex flex-col items-center gap-3 py-16" role="status">
        <Spinner size="lg" />
        {message && <p className="text-sm text-gray-600 dark:text-gray-400">{message}</p>}
      </div>
    </ConsentLayout>
  )
}

export function OAuthAuthorizePage() {
  const { t } = useTranslation()
  const { user, isLoading, forcePasswordChange, requirePasswordChange } = useAuth()
  const location = useLocation()
  const here = location.pathname + location.search

  const { params, duplicated } = useMemo(
    () => readAuthorizeRequest(new URLSearchParams(location.search)),
    [location.search],
  )
  const malformed = duplicated.length > 0 || isIncompleteRequest(params)

  const consent = useQuery({
    queryKey: ['oauthConsent', location.search],
    queryFn: () => getConsentInfo(params),
    enabled: !!user && !forcePasswordChange && !malformed,
    // Ask once per page load: a step-2 error navigates away, and a refetch
    // must never repeat that or replace what the user is looking at.
    retry: false,
    staleTime: Infinity,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })

  const [decision, setDecision] = useState<AuthorizeDecision | null>(null)
  const [redirecting, setRedirecting] = useState(false)
  const [submitError, setSubmitError] = useState('')
  const [accountChanged, setAccountChanged] = useState(false)
  // Double-submit guard that holds even before React re-renders the buttons.
  const submitted = useRef(false)
  const followedErrorRedirect = useRef(false)

  const loadFailure = consent.isError ? apiFailure(consent.error) : {}
  const errorRedirect = consent.data && isConsentRedirect(consent.data) ? consent.data : null
  const errorRedirectSafe = errorRedirect !== null && isHttpUrl(errorRedirect.redirect_to)
  const errorRedirectAuto = errorRedirectSafe && followsErrorRedirectAutomatically(errorRedirect)

  // A step-2 error (bad scope, resource, PKCE…) from a first-party or loopback
  // app goes straight back to it with the error the API put on `redirect_to`;
  // Allow is never shown.
  useEffect(() => {
    if (!errorRedirect || !errorRedirectAuto || followedErrorRedirect.current) return
    followedErrorRedirect.current = true
    window.location.assign(errorRedirect.redirect_to)
  }, [errorRedirect, errorRedirectAuto])

  // The server knows of a pending forced password change this tab may not
  // (it is not kept across reloads). Changing it comes first; `next` brings
  // the user back here afterwards.
  useEffect(() => {
    if (loadFailure.key === PASSWORD_CHANGE_REQUIRED) requirePasswordChange()
  }, [loadFailure.key, requirePasswordChange])

  if (isLoading) return <Waiting />

  if (!user) {
    return <Navigate to={withNext('/login', here)} replace />
  }

  if (forcePasswordChange) {
    return <Navigate to={withNext('/change-password', here)} replace />
  }

  if (malformed) {
    return <ConsentNotice title={t('oauthAuthorize.errorTitle')} message={t('oauthAuthorize.malformed')} />
  }

  if (consent.isPending || loadFailure.key === PASSWORD_CHANGE_REQUIRED) return <Waiting />

  if (consent.isError) {
    // An older server without this route answers a bare 404 too.
    if (loadFailure.key === SERVER_DISABLED || (loadFailure.status === 404 && !loadFailure.key)) {
      return <ConsentNotice title={t('oauthAuthorize.errorTitle')} message={t(`errors.${SERVER_DISABLED}`)} />
    }
    // Unknown client or unregistered redirect: shown here, never redirected.
    return (
      <ConsentNotice
        title={t('oauthAuthorize.errorTitle')}
        message={getLocalizedError(consent.error, t, 'oauthAuthorize.loadError')}
      />
    )
  }

  if (errorRedirect) {
    if (!errorRedirectSafe) {
      return <ConsentNotice title={t('oauthAuthorize.errorTitle')} message={t('oauthAuthorize.badRedirect')} />
    }
    if (!errorRedirectAuto) return <ConnectorErrorNotice redirect={errorRedirect} />
    return <Waiting message={t('oauthAuthorize.returning')} />
  }

  const info = consent.data as ConsentInfo

  if (redirecting) return <Waiting message={t('oauthAuthorize.returning')} />

  const decide = async (choice: AuthorizeDecision) => {
    if (submitted.current) return
    submitted.current = true
    setDecision(choice)
    setSubmitError('')
    try {
      const target = await submitConsent(params, choice, user.id)
      if (!isHttpUrl(target)) {
        setSubmitError(t('oauthAuthorize.badRedirect'))
        return
      }
      setRedirecting(true)
      window.location.href = target
    } catch (err) {
      const key = apiFailure(err).key
      if (key === PASSWORD_CHANGE_REQUIRED) {
        requirePasswordChange()
        return
      }
      if (key === ACCOUNT_CHANGED) {
        // The page shows an account this tab is no longer signed in as.
        // Nothing here is valid any more: only a reload can continue.
        setSubmitError(t(`errors.${ACCOUNT_CHANGED}`))
        setAccountChanged(true)
        setDecision(null)
        return
      }
      setSubmitError(getLocalizedError(err, t, 'oauthAuthorize.submitError'))
      submitted.current = false
      setDecision(null)
    }
  }

  const busy = decision !== null

  return (
    <ConsentLayout>
      <ConsentCard>
        <h1 className="text-xl font-bold text-gray-900 dark:text-gray-100 mb-6 text-center">
          {t('oauthAuthorize.title')}
        </h1>

        <div className="mb-6 text-center">
          <p
            className="text-lg font-semibold text-gray-900 dark:text-gray-100 break-words"
            data-testid="oauth-consent-client-name"
          >
            {info.client_name}
          </p>
          {info.first_party && (
            <span className="mt-2 inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-xs font-medium bg-indigo-100 text-indigo-700 dark:bg-indigo-900/40 dark:text-indigo-300">
              <ShieldCheck className="h-3.5 w-3.5" aria-hidden="true" />
              {t('oauthAuthorize.firstPartyLabel')}
            </span>
          )}
        </div>

        {!info.first_party && (
          <div
            className="mb-6 rounded-md border border-amber-300 bg-amber-50 p-4 dark:border-amber-700 dark:bg-amber-900/20"
            data-testid="oauth-consent-connector-warning"
          >
            <div className="flex gap-3">
              <AlertTriangle className="h-5 w-5 shrink-0 text-amber-600 dark:text-amber-400" aria-hidden="true" />
              <p className="text-sm text-gray-700 dark:text-gray-300">
                <Trans
                  i18nKey="oauthAuthorize.connectorWarning"
                  components={{
                    name: <Emphasis text={info.client_name} />,
                    host: <Emphasis text={info.redirect_host} mono />,
                  }}
                />
              </p>
            </div>
            <div className="mt-3 border-t border-amber-200 pt-3 dark:border-amber-800">
              <p className="text-xs font-medium uppercase tracking-wide text-amber-800 dark:text-amber-300">
                {t('oauthAuthorize.redirectHostLabel')}
              </p>
              <p
                className="mt-1 font-mono text-lg font-semibold break-all text-gray-900 dark:text-gray-100"
                data-testid="oauth-consent-redirect-host"
              >
                {info.redirect_host}
              </p>
            </div>
          </div>
        )}

        {info.loopback && (
          <p
            className="mb-6 flex items-start gap-2 rounded-md bg-gray-50 p-3 text-sm text-gray-700 dark:bg-gray-900/40 dark:text-gray-300"
            data-testid="oauth-consent-loopback-hint"
          >
            <Laptop className="mt-0.5 h-4 w-4 shrink-0 text-indigo-600 dark:text-indigo-400" aria-hidden="true" />
            <span>{t('oauthAuthorize.loopbackHint')}</span>
          </p>
        )}

        <div className="mb-6">
          <h2 className="text-sm font-medium text-gray-900 dark:text-gray-100 mb-1">
            {t('oauthAuthorize.permissionsHeading')}
          </h2>
          <p className="text-sm text-gray-600 dark:text-gray-400">
            {info.first_party ? t('oauthAuthorize.permissionsFirstParty') : t('oauthAuthorize.permissionsConnector')}
          </p>
        </div>

        <p className="text-sm text-gray-500 dark:text-gray-400 mb-6 text-center break-words">
          {t('oauthAuthorize.signedInAs', { name: user.display_name, email: user.email })}
        </p>

        {submitError && (
          <p role="alert" className="text-sm text-red-600 dark:text-red-400 mb-4 text-center">
            {submitError}
          </p>
        )}

        {accountChanged ? (
          <Button className="w-full" onClick={() => window.location.reload()}>
            <RotateCw className="h-4 w-4 mr-2" aria-hidden="true" />
            {t('oauthAuthorize.reload')}
          </Button>
        ) : (
          <div className="flex gap-3">
            <Button variant="secondary" className="flex-1" onClick={() => decide('deny')} disabled={busy}>
              {decision === 'deny' && <Spinner size="sm" className="mr-2" />}
              {t('oauthAuthorize.deny')}
            </Button>
            <Button className="flex-1" onClick={() => decide('allow')} disabled={busy}>
              {decision === 'allow' && <Spinner size="sm" className="mr-2 text-white" />}
              {t('oauthAuthorize.allow')}
            </Button>
          </div>
        )}
      </ConsentCard>
    </ConsentLayout>
  )
}
