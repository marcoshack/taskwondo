import { useEffect, useRef, useState } from 'react'
import { useTranslation, Trans } from 'react-i18next'
import { AppWindow, Check, Monitor, ShieldCheck } from 'lucide-react'
import { Button } from '@/components/ui/Button'
import { Modal } from '@/components/ui/Modal'
import { Spinner } from '@/components/ui/Spinner'
import { useOAuthGrants, useRevokeOAuthGrant, useRevokeOAuthSession } from '@/hooks/useOAuthGrants'
import type { OAuthGrant, OAuthSession } from '@/api/oauth'
import { getLocalizedError } from '@/utils/apiError'

// Preferences > Authentication > Connected apps (docs/specs/oauth.md,
// "Connected apps"): every app the user signed in to through the browser, each
// device it is signed in on, and a way to sign either out.

/**
 * A slot for `<Trans>` that renders an app's name from a prop. A connector's
 * name is self-declared, so it must never reach Trans `values`, which are
 * interpolated before the string is parsed for tags.
 */
function AppName({ text }: { text: string }) {
  return <strong className="font-semibold text-gray-900 dark:text-gray-100 break-words">{text}</strong>
}

function formatDateTime(value: string, locale: string): string {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  return date.toLocaleString(locale, { dateStyle: 'medium', timeStyle: 'short' })
}

interface SessionTarget {
  grant: OAuthGrant
  session: OAuthSession
}

export function ConnectedAppsTab() {
  const { t, i18n } = useTranslation()
  const { data: grants, isLoading, error } = useOAuthGrants()
  const revokeGrant = useRevokeOAuthGrant()
  const revokeSession = useRevokeOAuthSession()

  const [grantTarget, setGrantTarget] = useState<OAuthGrant | null>(null)
  const [sessionTarget, setSessionTarget] = useState<SessionTarget | null>(null)
  const [modalError, setModalError] = useState('')
  // Inline success marks: next to a grant after one of its devices signs out,
  // next to the description after a whole app is revoked (its row is gone).
  const [savedId, setSavedId] = useState<string | null>(null)
  const [revokedApp, setRevokedApp] = useState(false)
  const timers = useRef<ReturnType<typeof setTimeout>[]>([])

  useEffect(() => {
    const pending = timers.current
    return () => pending.forEach(clearTimeout)
  }, [])

  const flash = (apply: () => void, clear: () => void) => {
    apply()
    timers.current.push(setTimeout(clear, 2000))
  }

  const dateTime = (value: string | null) =>
    value ? formatDateTime(value, i18n.language) : t('preferences.authentication.connectedApps.never')

  function closeModals() {
    setGrantTarget(null)
    setSessionTarget(null)
    setModalError('')
  }

  async function handleRevokeGrant() {
    if (!grantTarget || revokeGrant.isPending) return
    setModalError('')
    try {
      await revokeGrant.mutateAsync(grantTarget.id)
      closeModals()
      flash(() => setRevokedApp(true), () => setRevokedApp(false))
    } catch (err) {
      setModalError(getLocalizedError(err, t, 'preferences.authentication.connectedApps.revokeFailed'))
    }
  }

  async function handleRevokeSession() {
    if (!sessionTarget || revokeSession.isPending) return
    setModalError('')
    const grantId = sessionTarget.grant.id
    try {
      await revokeSession.mutateAsync({ grantId, sessionId: sessionTarget.session.id })
      closeModals()
      flash(() => setSavedId(grantId), () => setSavedId((id) => (id === grantId ? null : id)))
    } catch (err) {
      setModalError(getLocalizedError(err, t, 'preferences.authentication.connectedApps.signOutFailed'))
    }
  }

  if (isLoading) {
    return (
      <div className="flex justify-center py-8"><Spinner /></div>
    )
  }

  return (
    <div className="mt-6">
      <div className="flex items-center gap-2 mb-6">
        <p className="text-sm text-gray-500 dark:text-gray-400">
          {t('preferences.authentication.connectedApps.description')}
        </p>
        {revokedApp && <Check className="h-4 w-4 shrink-0 text-green-500" aria-label={t('preferences.authentication.connectedApps.revoked')} />}
      </div>

      {error ? (
        <p role="alert" className="text-sm text-red-600 dark:text-red-400">
          {getLocalizedError(error, t, 'preferences.authentication.connectedApps.loadFailed')}
        </p>
      ) : !grants || grants.length === 0 ? (
        <div className="text-center py-8 text-gray-500 dark:text-gray-400">
          <AppWindow className="h-8 w-8 mx-auto mb-2 opacity-40" />
          <p>{t('preferences.authentication.connectedApps.empty')}</p>
        </div>
      ) : (
        <ul
          className="rounded-lg border border-gray-200 dark:border-gray-700 divide-y divide-gray-200 dark:divide-gray-700"
          aria-label={t('preferences.authentication.tabs.connectedApps')}
        >
          {grants.map((grant) => (
            <li
              key={grant.id}
              className="p-4 bg-white dark:bg-gray-800 first:rounded-t-lg last:rounded-b-lg"
              data-testid="oauth-grant"
            >
              <div className="flex items-start justify-between gap-3">
                <div className="flex items-start gap-3 min-w-0">
                  <AppWindow className="h-5 w-5 mt-0.5 shrink-0 text-gray-400" aria-hidden="true" />
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-medium text-gray-900 dark:text-gray-100 break-words">
                        {grant.client_name}
                      </span>
                      {grant.first_party ? (
                        <span className="inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-xs font-medium bg-indigo-100 text-indigo-700 dark:bg-indigo-900/40 dark:text-indigo-300">
                          <ShieldCheck className="h-3 w-3" aria-hidden="true" />
                          {t('oauthAuthorize.firstPartyLabel')}
                        </span>
                      ) : (
                        grant.redirect_host && (
                          <span
                            className="inline-flex items-center rounded px-1.5 py-0.5 font-mono text-xs bg-gray-100 text-gray-700 dark:bg-gray-700 dark:text-gray-300 break-all"
                            data-testid="oauth-grant-redirect-host"
                          >
                            {grant.redirect_host}
                          </span>
                        )
                      )}
                      {savedId === grant.id && <Check className="h-4 w-4 text-green-500" aria-label={t('preferences.authentication.connectedApps.signedOut')} />}
                    </div>
                    <div className="text-xs text-gray-500 dark:text-gray-400 mt-1 flex flex-wrap gap-x-3 gap-y-0.5">
                      <span>{t('preferences.authentication.connectedApps.scope')}: <span className="font-mono">{grant.scope}</span></span>
                      <span>{t('preferences.authentication.connectedApps.authorized')}: {dateTime(grant.created_at)}</span>
                      <span>{t('preferences.authentication.connectedApps.lastUsed')}: {dateTime(grant.last_used_at)}</span>
                    </div>
                  </div>
                </div>
                <Button
                  variant="secondary"
                  size="sm"
                  className="shrink-0"
                  onClick={() => {
                    setModalError('')
                    setGrantTarget(grant)
                  }}
                >
                  {t('preferences.authentication.connectedApps.revoke')}
                </Button>
              </div>

              {grant.sessions.length === 0 ? (
                <p className="mt-3 ml-8 text-xs text-gray-500 dark:text-gray-400">
                  {t('preferences.authentication.connectedApps.noSessions')}
                </p>
              ) : (
                <ul className="mt-3 ml-8 space-y-2" aria-label={t('preferences.authentication.connectedApps.sessions')}>
                  {grant.sessions.map((session) => (
                    <li
                      key={session.id}
                      className="flex items-start justify-between gap-3 rounded-md bg-gray-50 dark:bg-gray-900/40 px-3 py-2"
                      data-testid="oauth-session"
                    >
                      <div className="flex items-start gap-2 min-w-0">
                        <Monitor className="h-4 w-4 mt-0.5 shrink-0 text-gray-400" aria-hidden="true" />
                        <div className="min-w-0">
                          {session.user_agent ? (
                            <p className="font-mono text-xs text-gray-500 dark:text-gray-400 break-all">{session.user_agent}</p>
                          ) : (
                            <p className="text-xs italic text-gray-500 dark:text-gray-400">
                              {t('preferences.authentication.connectedApps.unknownDevice')}
                            </p>
                          )}
                          <p className="text-xs text-gray-500 dark:text-gray-400 mt-0.5 flex flex-wrap gap-x-3">
                            <span>{t('preferences.authentication.connectedApps.signedIn')}: {dateTime(session.created_at)}</span>
                            <span>{t('preferences.authentication.connectedApps.lastUsed')}: {dateTime(session.last_used_at)}</span>
                          </p>
                        </div>
                      </div>
                      {/* With one device, signing it out is the same as Revoke. */}
                      {grant.sessions.length >= 2 && (
                        <Button
                          variant="ghost"
                          size="sm"
                          className="shrink-0"
                          onClick={() => {
                            setModalError('')
                            setSessionTarget({ grant, session })
                          }}
                        >
                          {t('preferences.authentication.connectedApps.signOut')}
                        </Button>
                      )}
                    </li>
                  ))}
                </ul>
              )}
            </li>
          ))}
        </ul>
      )}

      <Modal
        open={!!grantTarget}
        onClose={closeModals}
        title={t('preferences.authentication.connectedApps.revokeConfirmTitle')}
      >
        <div className="p-4">
          <p className="text-sm text-gray-600 dark:text-gray-400 mb-4">
            <Trans
              i18nKey="preferences.authentication.connectedApps.revokeConfirmBody"
              components={{ name: <AppName text={grantTarget?.client_name ?? ''} /> }}
            />
          </p>
          {modalError && (
            <p role="alert" className="text-sm text-red-600 dark:text-red-400 mb-4">{modalError}</p>
          )}
          <div className="flex justify-end gap-2">
            <Button variant="secondary" onClick={closeModals}>{t('common.cancel')}</Button>
            <Button variant="danger" onClick={handleRevokeGrant} disabled={revokeGrant.isPending}>
              {revokeGrant.isPending && <Spinner size="sm" className="mr-2 text-white" />}
              {t('preferences.authentication.connectedApps.revoke')}
            </Button>
          </div>
        </div>
      </Modal>

      <Modal
        open={!!sessionTarget}
        onClose={closeModals}
        title={t('preferences.authentication.connectedApps.signOutConfirmTitle')}
      >
        <div className="p-4">
          <p className="text-sm text-gray-600 dark:text-gray-400 mb-2">
            <Trans
              i18nKey="preferences.authentication.connectedApps.signOutConfirmBody"
              components={{ name: <AppName text={sessionTarget?.grant.client_name ?? ''} /> }}
            />
          </p>
          <p className="font-mono text-xs text-gray-500 dark:text-gray-400 break-all mb-4">
            {sessionTarget?.session.user_agent || t('preferences.authentication.connectedApps.unknownDevice')}
          </p>
          {modalError && (
            <p role="alert" className="text-sm text-red-600 dark:text-red-400 mb-4">{modalError}</p>
          )}
          <div className="flex justify-end gap-2">
            <Button variant="secondary" onClick={closeModals}>{t('common.cancel')}</Button>
            <Button variant="danger" onClick={handleRevokeSession} disabled={revokeSession.isPending}>
              {revokeSession.isPending && <Spinner size="sm" className="mr-2 text-white" />}
              {t('preferences.authentication.connectedApps.signOut')}
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
