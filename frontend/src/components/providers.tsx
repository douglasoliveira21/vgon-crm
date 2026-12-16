'use client'

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Toaster } from 'react-hot-toast'
import { useEffect, useState } from 'react'
import { GlobalNotifications } from '@/components/global-notifications'
import { GlobalRequestFeedback } from '@/components/global-request-feedback'
import { useAuthStore } from '@/store/auth'

export function Providers({ children }: { children: React.ReactNode }) {
  const [queryClient] = useState(() => new QueryClient({
    defaultOptions: {
      queries: {
        staleTime: 30 * 1000,
        retry: 1,
      },
    },
  }))

  // Another account in the same tab must not see the previous one's data.
  useEffect(() => useAuthStore.subscribe((state, previous) => {
    if (previous.user && state.user?.id !== previous.user.id) queryClient.clear()
  }), [queryClient])

  return (
    <QueryClientProvider client={queryClient}>
      <GlobalNotifications />
      <GlobalRequestFeedback />
      {children}
      <Toaster
        position="top-right"
        toastOptions={{
          duration: 4000,
          style: {
            background: '#1e293b',
            color: '#f1f5f9',
            borderRadius: '12px',
          },
        }}
      />
    </QueryClientProvider>
  )
}
