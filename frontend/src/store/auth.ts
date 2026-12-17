import { create } from 'zustand'
import api from '@/lib/api'
import wsService from '@/lib/websocket'

interface User {
  id: string
  name: string
  email: string
  company_id: string
  role_slug: string
  role_name: string
  avatar_url?: string
  phone?: string
  is_online: boolean
  availability_status?: 'online' | 'offline' | 'busy'
  is_super_admin?: boolean
  two_factor_enabled?: boolean
  spellcheck_enabled?: boolean
}

interface AuthState {
  user: User | null
  isAuthenticated: boolean
  isLoading: boolean
  isReconnecting: boolean
  login: (email: string, password: string, totpCode?: string, captchaToken?: string) => Promise<void>
  register: (companyName: string, name: string, email: string, password: string) => Promise<void>
  updateUser: (user: User) => void
  updateProfile: (data: { name: string; phone?: string }) => Promise<void>
  updateStatus: (status: 'online' | 'busy') => Promise<void>
  updateSettings: (data: { spellcheck_enabled?: boolean }) => Promise<void>
  uploadAvatar: (file: File) => Promise<void>
  logout: () => void
  checkAuth: () => void
}

let checkAuthPromise: Promise<void> | null = null
let lastCheckAuthAt = 0

export const useAuthStore = create<AuthState>((set, get) => ({
  user: null,
  isAuthenticated: false,
  isLoading: false,
  isReconnecting: false,

  login: async (email: string, password: string, totpCode?: string, captchaToken?: string) => {
    set({ isLoading: true })
    try {
      const response = await api.post('/auth/login', { email, password, totp_code: totpCode, captcha_token: captchaToken })
      const { user } = response.data
      wsService.connect()

      set({ user, isAuthenticated: true, isLoading: false })
    } catch (error: any) {
      set({ isLoading: false })
      throw new Error(error.response?.data?.error || 'Erro ao fazer login')
    }
  },

  register: async (companyName: string, name: string, email: string, password: string) => {
    set({ isLoading: true })
    try {
      const response = await api.post('/auth/register', {
        company_name: companyName,
        name,
        email,
        password,
      })
      const { user } = response.data
      wsService.connect()

      set({ user, isAuthenticated: true, isLoading: false })
    } catch (error: any) {
      set({ isLoading: false })
      throw new Error(error.response?.data?.error || 'Erro ao criar conta')
    }
  },

  updateUser: (user: User) => set({ user }),

  updateProfile: async (data) => {
    const response = await api.put('/me', data)
    set({ user: response.data })
  },

  updateStatus: async (status) => {
    const response = await api.put('/me/status', { status })
    set({ user: response.data })
  },

  updateSettings: async (data) => {
    const response = await api.put('/me/settings', data)
    set({ user: response.data })
  },

  uploadAvatar: async (file) => {
    const formData = new FormData()
    formData.append('avatar', file)
    const response = await api.post('/me/avatar', formData, {
      headers: { 'Content-Type': 'multipart/form-data' },
    })
    set({ user: response.data })
  },

  logout: () => {
    void api.post('/auth/logout').catch(() => undefined)
    wsService.disconnect()
    set({ user: null, isAuthenticated: false })
  },

  checkAuth: () => {
    const now = Date.now()
    if (checkAuthPromise || now - lastCheckAuthAt < 5000) {
      return
    }

    lastCheckAuthAt = now
    set({ isLoading: true })
    checkAuthPromise = api.get('/me').then((response) => {
      wsService.connect()
      set({ user: response.data, isAuthenticated: true, isLoading: false, isReconnecting: false })
    }).catch((error: any) => {
      const status = error.response?.status
      if (!status || status === 429 || status >= 500) {
        // The server is busy or restarting, which says nothing about the
        // session: sending the person to the login lost what they were doing.
        set({ isLoading: false, isReconnecting: true })
        setTimeout(() => {
          lastCheckAuthAt = 0
          get().checkAuth()
        }, 4000)
        return
      }
      set({ isReconnecting: false })
      set({ user: null, isAuthenticated: false, isLoading: false })
    }).finally(() => {
      checkAuthPromise = null
    })
  },
}))
