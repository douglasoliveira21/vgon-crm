'use client'

import { useEffect, useRef } from 'react'
import { useRouter } from 'next/navigation'
import toast from 'react-hot-toast'
import api from '@/lib/api'
import wsService from '@/lib/websocket'
import { useAuthStore } from '@/store/auth'

type IncomingMessage = {
  id: string
  conversation_id: string
  sender_type: string
  sender_id?: string
  content?: string
  message_type?: string
}

type ConversationInfo = {
  id: string
  assigned_to?: string | null
}

type TeamNotice = {
  conversation_id?: string
  title?: string
  content?: string
}

type OperationalAlert = {
  title?: string
  content?: string
  type?: string
}

const getJsonSetting = (key: string) => {
  try {
    return JSON.parse(localStorage.getItem(key) || '{}')
  } catch {
    return {}
  }
}

const getMessagePreview = (msg: IncomingMessage) => {
  if (msg.content) return msg.content
  if (msg.message_type === 'image') return 'Imagem recebida'
  if (msg.message_type === 'gif') return 'GIF recebido'
  if (msg.message_type === 'audio') return 'Áudio recebido'
  if (msg.message_type === 'video') return 'Vídeo recebido'
  return 'Mídia recebida'
}

const playNotificationSound = () => {
  try {
    const settings = getJsonSetting('notification_settings')
    if (settings.enabled === false) return

    const soundFile = settings.sound || 'notification-1'
    const volume = settings.volume != null ? settings.volume / 100 : 0.5
    const audio = new Audio(`/sounds/${soundFile}.wav`)
    audio.volume = Math.min(Math.max(volume, 0), 1)
    audio.preload = 'auto'
    audio.play().catch(() => {})
  } catch {}
}

const showBrowserNotification = (msg: IncomingMessage, preview: string) => {
  try {
    const settings = getJsonSetting('notification_settings')
    if (settings.browserEnabled === false) return
    if (!('Notification' in window) || Notification.permission !== 'granted') return

    const notification = new Notification('Nova mensagem no VGON Chat', {
      body: preview,
      icon: '/favicon.png',
      badge: '/favicon.png',
      tag: msg.conversation_id,
      silent: false,
      requireInteraction: document.visibilityState !== 'visible',
    })

    notification.onclick = () => {
      window.focus()
      window.location.href = `/conversations?conversation=${msg.conversation_id}`
      notification.close()
    }
  } catch {}
}

const showOperationalBrowserNotification = (alert: OperationalAlert) => {
  try {
    const settings = getJsonSetting('notification_settings')
    if (settings.browserEnabled === false) return
    if (!('Notification' in window) || Notification.permission !== 'granted') return

    const notification = new Notification(alert.title || 'Alerta operacional', {
      body: alert.content || 'Verifique o sistema.',
      icon: '/favicon.png',
      badge: '/favicon.png',
      tag: `operational-${alert.type || 'alert'}`,
      silent: false,
      requireInteraction: true,
    })
    notification.onclick = () => {
      window.focus()
      window.location.href = '/channels'
      notification.close()
    }
  } catch {}
}

export function GlobalNotifications() {
  const router = useRouter()
  const { isAuthenticated, user } = useAuthStore()
  const seenMessagesRef = useRef<Set<string>>(new Set())
  const conversationsRef = useRef<Map<string, ConversationInfo>>(new Map())

  useEffect(() => {
    if (!isAuthenticated) return

    const settings = getJsonSetting('notification_settings')
    if (settings.browserEnabled === false) return

    if ('Notification' in window && Notification.permission === 'default') {
      Notification.requestPermission().catch(() => {})
    }
  }, [isAuthenticated])

  useEffect(() => {
    if (!isAuthenticated || !user?.id) return

    const shouldAlert = async (msg: IncomingMessage) => {
      let conversation: ConversationInfo
      try {
        const response = await api.get(`/conversations/${msg.conversation_id}`)
        conversation = response.data as ConversationInfo
        conversationsRef.current.set(msg.conversation_id, conversation)
      } catch {
        conversationsRef.current.delete(msg.conversation_id)
        return false
      }

      const alertEvents = getJsonSetting('notification_alert_events')
      if (conversation.assigned_to === user.id) {
        return alertEvents.assigned_to_me !== false
      }
      if (!conversation.assigned_to) {
        return alertEvents.unassigned !== false
      }
      return alertEvents.assigned_to_others === true
    }

    const handleNewMessage = async (msg: IncomingMessage) => {
      if (!msg?.id || seenMessagesRef.current.has(msg.id)) return
      seenMessagesRef.current.add(msg.id)

      if (msg.sender_type !== 'contact') return
      if (!(await shouldAlert(msg))) return

      const preview = getMessagePreview(msg)

      toast(preview, {
        duration: 5000,
      })

      showBrowserNotification(msg, preview)
      playNotificationSound()
    }

    wsService.on('new_message', handleNewMessage)
    return () => wsService.off('new_message', handleNewMessage)
  }, [isAuthenticated, user?.id])

  // Mentions in internal notes and the bot's "notificação interna" block.
  useEffect(() => {
    if (!isAuthenticated) return

    const handleNotice = (notice: TeamNotice) => {
      const href = notice.conversation_id ? `/conversations?conversation=${notice.conversation_id}` : ''
      toast(
        (item) => (
          <button
            type="button"
            className="text-left"
            onClick={() => {
              toast.dismiss(item.id)
              if (href) router.push(href)
            }}
          >
            <strong className="block text-sm">{notice.title || 'Aviso'}</strong>
            <span className="text-sm">{notice.content}</span>
          </button>
        ),
        { duration: 10000, icon: '🔔' }
      )
      playNotificationSound()
    }

    wsService.on('notification', handleNotice)
    return () => wsService.off('notification', handleNotice)
  }, [isAuthenticated, router])

  useEffect(() => {
    if (!isAuthenticated) return

    const handleOperationalAlert = (alert: OperationalAlert) => {
      toast.error(alert.content || alert.title || 'Alerta operacional', { duration: 8000 })
      showOperationalBrowserNotification(alert)
      playNotificationSound()
    }

    wsService.on('operational_alert', handleOperationalAlert)
    return () => wsService.off('operational_alert', handleOperationalAlert)
  }, [isAuthenticated])

  return null
}
