import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { listOAuthGrants, revokeOAuthGrant, revokeOAuthSession } from '@/api/oauth'

const GRANTS_KEY = ['oauthGrants'] as const

export function useOAuthGrants() {
  return useQuery({
    queryKey: GRANTS_KEY,
    queryFn: listOAuthGrants,
  })
}

export function useRevokeOAuthGrant() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (grantId: string) => revokeOAuthGrant(grantId),
    // Refetch on failure too: a 404 means another tab or device already did it.
    onSettled: () => qc.invalidateQueries({ queryKey: GRANTS_KEY }),
  })
}

export function useRevokeOAuthSession() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ grantId, sessionId }: { grantId: string; sessionId: string }) =>
      revokeOAuthSession(grantId, sessionId),
    // Refetch on failure too: a 404 means another tab or device already did it.
    onSettled: () => qc.invalidateQueries({ queryKey: GRANTS_KEY }),
  })
}
