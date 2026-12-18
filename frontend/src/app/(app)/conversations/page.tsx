'use client'

import { memo, useEffect, useMemo, useState, useRef } from 'react'
import { useSearchParams } from 'next/navigation'
import api from '@/lib/api'
import wsService from '@/lib/websocket'
import { useAuthStore } from '@/store/auth'
import {
  Search,
  Send,
  Paperclip,
  Mic,
  MicOff,
  Smile,
  MoreVertical,
  Phone,
  UserPlus,
  Tag,
  ArrowRightLeft,
  ChevronRight,
  AlertCircle,
  CheckCheck,
  Check,
  CheckCircle,
  Image,
  FileText,
  X,
  MessageSquare,
  AtSign,
  PhoneCall,
  File,
  Video,
  Camera,
  RotateCcw,
  UsersRound,
  Building2,
  Timer,
  MailOpen,
  ArrowLeft,
  Loader2,
  Ban,
  Unlink,
  ImageOff,
  Play,
  Pause,
  Download,
  UserRound,
  StickyNote,
} from 'lucide-react'
import { clsx } from 'clsx'
import toast from 'react-hot-toast'
import { SafeImage } from '@/components/safe-image'
import { presenceMeta, presenceOf, sortByPresence } from '@/lib/presence'

interface Conversation {
  id: string
  contact_id?: string
  contact_name: string
  contact_phone: string
  contact_avatar_url?: string
  customer_company_id?: string
  customer_company_name?: string
  glpi_cnpj?: string
  glpi_entity_name?: string
  first_response_due_at?: string
  resolution_due_at?: string
  first_response_at?: string
  resolved_at?: string
  last_message_preview: string
  last_message_at: string
  unread_count: number
  status: string
  assigned_to?: string
  assigned_to_name?: string
  channel_name?: string
  channel_type?: string
  team_id?: string
  team_name?: string
  created_at: string
}

interface Message {
  id: string
  conversation_id: string
  sender_type: string
  sender_id?: string
  content?: string
  // Sidebar preview label for this message (e.g. "🎵 Áudio" when content is
  // empty), sent alongside content so the live WS update matches what a
  // page reload shows via the persisted conversations.last_message_preview.
  preview?: string
  message_type: string
  media_url?: string
  media_filename?: string
  status: string
  is_private: boolean
  sender_name?: string
  sender_avatar_url?: string
  reply_to_content?: string
  reply_to_sender?: string
  created_at: string
}

const CONVERSATIONS_PAGE_SIZE = 50

function isTouchDevice() {
  return typeof window !== 'undefined' && window.matchMedia?.('(pointer: coarse)').matches
}

// Matches the backend's per-file cap (25MB). The file travels as base64,
// which adds about a third, so anything larger is rejected before uploading.
const MAX_UPLOAD_BYTES = 25 * 1024 * 1024

const URL_REGEX =/((?:https?:\/\/|www\.|(?:[a-z0-9-]+\.)+[a-z]{2,})[^\s<>"']*)/gi
const TRAILING_PUNCTUATION_REGEX = /[.,!?;:)\]}]+$/

function renderTextWithLinks(text: string, isOwnMessage: boolean) {
  const parts: React.ReactNode[] = []
  let lastIndex = 0
  const urlRegex = new RegExp(URL_REGEX)
  let match: RegExpExecArray | null

  while ((match = urlRegex.exec(text)) !== null) {
    const rawUrl = match[0]
    const index = match.index
    if (index > 0 && text[index - 1] === '@') {
      continue
    }
    if (index > lastIndex) {
      parts.push(text.slice(lastIndex, index))
    }

    const trailing = rawUrl.match(TRAILING_PUNCTUATION_REGEX)?.[0] || ''
    const cleanUrl = trailing ? rawUrl.slice(0, -trailing.length) : rawUrl
    const href = /^https?:\/\//i.test(cleanUrl) ? cleanUrl : `https://${cleanUrl}`

    parts.push(
      <a
        key={`${index}-${cleanUrl}`}
        href={href}
        target="_blank"
        rel="noopener noreferrer"
        className={clsx(
          'underline underline-offset-2 break-all',
          isOwnMessage ? 'text-white font-medium' : 'text-primary-600 hover:text-primary-700'
        )}
      >
        {cleanUrl}
      </a>
    )

    if (trailing) {
      parts.push(trailing)
    }
    lastIndex = index + rawUrl.length
  }

  if (lastIndex < text.length) {
    parts.push(text.slice(lastIndex))
  }

  return parts.length > 0 ? parts : text
}

type WhatsAppInlineRule = {
  marker: string
  tag: 'strong' | 'em' | 's' | 'code'
  nested: boolean
  multiline: boolean
}

// Probed in this order so the triple backtick wins over the single-character
// markers it would otherwise be read as.
const WHATSAPP_INLINE_RULES: WhatsAppInlineRule[] = [
  { marker: '```', tag: 'code', nested: false, multiline: true },
  { marker: '*', tag: 'strong', nested: true, multiline: false },
  { marker: '_', tag: 'em', nested: true, multiline: false },
  { marker: '~', tag: 's', nested: true, multiline: false },
]

// Latin-1 letter ranges are spelled out instead of \p{L} because the project
// compiles without the regex "u" flag. The × and ÷ symbols are left out.
const WHATSAPP_WORD_CHAR_REGEX = /[0-9A-Za-zÀ-ÖØ-öø-ÿ]/

// WhatsApp only treats a marker as formatting at a word boundary, so "2*3*4"
// and "nome_do_campo" have to stay literal.
function isWhatsAppMarkerBoundary(char: string | undefined) {
  return char === undefined || !WHATSAPP_WORD_CHAR_REGEX.test(char)
}

function findWhatsAppMarkup(text: string) {
  for (let index = 0; index < text.length; index++) {
    for (const rule of WHATSAPP_INLINE_RULES) {
      if (!text.startsWith(rule.marker, index)) continue
      if (!isWhatsAppMarkerBoundary(text[index - 1])) continue
      const contentStart = index + rule.marker.length
      const closeIndex = text.indexOf(rule.marker, contentStart)
      if (closeIndex === -1 || closeIndex === contentStart) continue
      const content = text.slice(contentStart, closeIndex)
      if (/^\s|\s$/.test(content)) continue
      if (!rule.multiline && content.includes('\n')) continue
      const end = closeIndex + rule.marker.length
      if (!isWhatsAppMarkerBoundary(text[end])) continue
      return { rule, content, start: index, end }
    }
  }
  return null
}

// Renders WhatsApp's own markup (*negrito*, _itálico_, ~riscado~ and
// ```monospaçado```) as real formatting instead of leaving the raw markers on
// screen, keeping link detection working inside the formatted runs.
function renderWhatsAppText(text: string, isOwnMessage: boolean, keyPrefix = 'wa'): React.ReactNode[] {
  const nodes: React.ReactNode[] = []
  let rest = text
  let cursor = 0

  while (rest.length > 0) {
    const match = findWhatsAppMarkup(rest)
    if (!match) {
      nodes.push(<span key={`${keyPrefix}-${cursor}`}>{renderTextWithLinks(rest, isOwnMessage)}</span>)
      break
    }
    if (match.start > 0) {
      nodes.push(
        <span key={`${keyPrefix}-${cursor}`}>
          {renderTextWithLinks(rest.slice(0, match.start), isOwnMessage)}
        </span>
      )
    }
    const key = `${keyPrefix}-${cursor + match.start}`
    const inner = match.rule.nested
      ? renderWhatsAppText(match.content, isOwnMessage, `${key}-n`)
      : match.content
    switch (match.rule.tag) {
      case 'strong':
        nodes.push(<strong key={key} className="font-semibold">{inner}</strong>)
        break
      case 'em':
        nodes.push(<em key={key} className="italic">{inner}</em>)
        break
      case 's':
        nodes.push(<s key={key} className="line-through">{inner}</s>)
        break
      case 'code':
        nodes.push(<code key={key} className="font-mono text-[0.95em]">{inner}</code>)
        break
    }
    cursor += match.end
    rest = rest.slice(match.end)
  }

  return nodes
}

// Memoized: the chat page re-renders on every keystroke in the composer, and
// without this every visible message re-parsed its WhatsApp markup each time.
const MessageText = memo(function MessageText({ content, isOwn }: { content: string; isOwn: boolean }) {
  return <>{renderWhatsAppText(content, isOwn)}</>
})

// Plain-text spots (the quoted reply preview) can't show formatting, so drop
// the markers there instead of leaking them as literal asterisks.
function stripWhatsAppMarkup(text: string): string {
  let result = ''
  let rest = text

  while (rest.length > 0) {
    const match = findWhatsAppMarkup(rest)
    if (!match) {
      result += rest
      break
    }
    result += rest.slice(0, match.start)
    result += match.rule.nested ? stripWhatsAppMarkup(match.content) : match.content
    rest = rest.slice(match.end)
  }

  return result
}

function LoadingState({ label }: { label: string }) {
  return (
    <div className="flex h-full min-h-[180px] flex-col items-center justify-center gap-3 text-sm text-gray-500">
      <Loader2 size={28} className="animate-spin text-primary-600" />
      <span>{label}</span>
    </div>
  )
}

interface UserItem {
  id: string
  name: string
  email: string
  role_name?: string
  avatar_url?: string
  is_online: boolean
  availability_status?: 'online' | 'offline' | 'busy'
}

interface TeamItem {
  id: string
  name: string
  member_count: number
}

interface ContactDeal {
  id: string
  title: string
  status: string
  funnel_name?: string
  stage_name?: string
}

interface CustomerCompany {
  id: string
  name: string
}

// Incoming WebSocket messages aren't guaranteed to arrive in chronological
// order (e.g. a text message can be broadcast before an earlier media
// message that took longer to download/scan), so appending blindly at the
// end can visually scramble the conversation. Insert by created_at instead.
function insertMessageInOrder(list: Message[], message: Message): Message[] {
  const newTime = new Date(message.created_at).getTime()
  const insertAt = list.findIndex((m) => new Date(m.created_at).getTime() > newTime)
  if (insertAt === -1) return [...list, message]
  return [...list.slice(0, insertAt), message, ...list.slice(insertAt)]
}

export default function ConversationsPage() {
  const { user } = useAuthStore()
  const searchParams = useSearchParams()
  const [conversations, setConversations] = useState<Conversation[]>([])
  const conversationsRef = useRef<Conversation[]>([])
  // Read from async callbacks (recording stop, uploads) that would otherwise
  // see whichever conversation was open when the callback was created.
  const selectedConvRef = useRef<Conversation | null>(null)
  const typingTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const composerRef = useRef<HTMLTextAreaElement>(null)
  const [showContactPanel, setShowContactPanel] = useState(false)
  const [hasMoreConversations, setHasMoreConversations] = useState(false)
  const [loadingMoreConversations, setLoadingMoreConversations] = useState(false)
  // Defaults to true so the first (server) render matches a desktop layout.
  const [isWideScreen, setIsWideScreen] = useState(true)
  useEffect(() => {
    const query = window.matchMedia('(min-width: 1280px)')
    const sync = () => setIsWideScreen(query.matches)
    sync()
    query.addEventListener('change', sync)
    return () => query.removeEventListener('change', sync)
  }, [])
  const recordingConversationIdRef = useRef<string>('')
  const [selectedConv, setSelectedConv] = useState<Conversation | null>(null)
  const [showResolvedScreen, setShowResolvedScreen] = useState(false)
  const [messages, setMessages] = useState<Message[]>([])
  const [newMessage, setNewMessage] = useState('')
  const [search, setSearch] = useState('')
  const [filter, setFilter] = useState('mine')
  const [statusFilter, setStatusFilter] = useState('')
  const [loading, setLoading] = useState(true)
  const [messagesLoading, setMessagesLoading] = useState(false)
  const [messagesOffset, setMessagesOffset] = useState(0)
  const [hasMoreMessages, setHasMoreMessages] = useState(false)
  const [loadingMore, setLoadingMore] = useState(false)
  const [failedMediaIds, setFailedMediaIds] = useState<Record<string, boolean>>({})
  const messagesEndRef = useRef<HTMLDivElement>(null)
  const fileInputRef = useRef<HTMLInputElement>(null)

  // Modals
  const [showTransferModal, setShowTransferModal] = useState(false)
  const [showMentionModal, setShowMentionModal] = useState(false)
  const [showAttachMenu, setShowAttachMenu] = useState(false)
  const [showCallModal, setShowCallModal] = useState(false)

  // Data for modals
  const [users, setUsers] = useState<UserItem[]>([])
  const [teams, setTeams] = useState<TeamItem[]>([])
  const [companies, setCompanies] = useState<CustomerCompany[]>([])

  // Audio recording
  const [isRecording, setIsRecording] = useState(false)
  const [recordingTime, setRecordingTime] = useState(0)
  const [recordingLevels, setRecordingLevels] = useState<number[]>([])
  const [contactTyping, setContactTyping] = useState(false)
  const [contactRecording, setContactRecording] = useState(false)
  const [isDragging, setIsDragging] = useState(false)

  // Attachment preview
  const [pendingFile, setPendingFile] = useState<{ file: File; preview: string; type: string } | null>(null)
  const [sendingFile, setSendingFile] = useState(false)
  const [pendingCaption, setPendingCaption] = useState('')

  // Enlarged contact photo viewer
  const [avatarPreview, setAvatarPreview] = useState<{ url: string; name: string } | null>(null)

  // Tab unread counts
  const [tabUnreadCounts, setTabUnreadCounts] = useState<{ mine: number; unassigned: number; all: number }>({ mine: 0, unassigned: 0, all: 0 })
  const [showEmojiPicker, setShowEmojiPicker] = useState(false)

  // Context menu & reply
  const [contextMenu, setContextMenu] = useState<{ x: number; y: number; message: Message } | null>(null)
  const [conversationContextMenu, setConversationContextMenu] = useState<{ x: number; y: number; conversation: Conversation } | null>(null)
  const [showConversationMenu, setShowConversationMenu] = useState(false)
  const [replyingTo, setReplyingTo] = useState<Message | null>(null)
  // An internal note is only seen by the team; it never goes to the customer.
  const [noteMode, setNoteMode] = useState(false)
  const draftsRef = useRef<Map<string, { text: string; reply: Message | null; note: boolean }>>(new Map())
  const draftOwnerRef = useRef('')
  const mediaRecorderRef = useRef<MediaRecorder | null>(null)
  const audioChunksRef = useRef<Blob[]>([])
  const recordingIntervalRef = useRef<NodeJS.Timeout | null>(null)
  const recordingAudioCtxRef = useRef<AudioContext | null>(null)
  const recordingLevelIntervalRef = useRef<NodeJS.Timeout | null>(null)
  const recordingCancelledRef = useRef(false)

  // Quick replies
  const [quickReplies, setQuickReplies] = useState<{ id: string; shortcut: string; title: string | null; content: string; category: string | null }[]>([])
  const [showQuickReplies, setShowQuickReplies] = useState(false)
  const [quickReplyFilter, setQuickReplyFilter] = useState('')
  const [selectedQuickReplyIndex, setSelectedQuickReplyIndex] = useState(0)
  const channelFilter = searchParams.get('channel') || ''
  const conversationFilter = searchParams.get('conversation') || ''
  const teamFilter = searchParams.get('team_id') || ''
  const mentionsFilter = searchParams.get('mentions') === 'true'
  const viewFilter = searchParams.get('view') || ''
  const conversationsAbortRef = useRef<AbortController | null>(null)
  const tabCountsAbortRef = useRef<AbortController | null>(null)
  const messagesAbortRef = useRef<AbortController | null>(null)
  const conversationsRequestRef = useRef(0)
  const tabCountsRequestRef = useRef(0)
  const messagesRequestRef = useRef(0)
  const conversationsDebounceRef = useRef<NodeJS.Timeout | null>(null)
  const tabCountsInFlightRef = useRef(false)
  const messagesInFlightRef = useRef(false)
  const lastTabCountsFetchRef = useRef(0)
  const lastMessagesFetchRef = useRef(0)
  const messagesErrorUntilRef = useRef(0)

  useEffect(() => {
    if (viewFilter === 'mine' || viewFilter === 'unassigned' || viewFilter === 'all') {
      setFilter(viewFilter)
    }
    if (teamFilter || mentionsFilter) {
      setFilter('all')
    }
  }, [viewFilter, teamFilter, mentionsFilter])

  useEffect(() => {
    if (conversationsDebounceRef.current) {
      clearTimeout(conversationsDebounceRef.current)
    }
    // Longer debounce while typing a search so each keystroke isn't a query.
    conversationsDebounceRef.current = setTimeout(() => {
      fetchConversations()
    }, search.trim() ? 350 : 100)

    return () => {
      if (conversationsDebounceRef.current) {
        clearTimeout(conversationsDebounceRef.current)
      }
    }
  }, [filter, statusFilter, channelFilter, teamFilter, mentionsFilter, search, user?.id])

  useEffect(() => {
    fetchTabUnreadCounts()
    fetchUsers()
    fetchTeams()
    fetchQuickReplies()
    fetchCompanies()
  }, [channelFilter, teamFilter, mentionsFilter, user?.id])

  // Opens ?conversation=<id> (notifications, search, alerts). The conversation
  // is asked to the server: it may be resolved, someone else's or simply not
  // in the tab on screen. The parameter is then dropped from the address, so
  // the same link works again later and never pulls the attendant back.
  const appliedConversationFilterRef = useRef('')
  useEffect(() => {
    if (!conversationFilter) {
      appliedConversationFilterRef.current = ''
      return
    }
    if (!user?.id || appliedConversationFilterRef.current === conversationFilter) return
    appliedConversationFilterRef.current = conversationFilter
    api.get(`/conversations/${conversationFilter}`)
      .then((response) => selectConversation(response.data as Conversation))
      .catch(() => toast.error('Esta conversa não existe mais ou você não tem acesso a ela'))
      .finally(() => {
        const params = new URLSearchParams(window.location.search)
        if (params.get('conversation') !== conversationFilter) return
        params.delete('conversation')
        const query = params.toString()
        window.history.replaceState(null, '', window.location.pathname + (query ? `?${query}` : ''))
      })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [conversationFilter, user?.id])

  // Each conversation keeps its own unsent text. There was a single box for
  // all of them, so text written for one customer could be sent to another.
  useEffect(() => {
    const next = selectedConv?.id || ''
    if (draftOwnerRef.current === next) return
    if (draftOwnerRef.current) {
      if (newMessage.trim()) draftsRef.current.set(draftOwnerRef.current, { text: newMessage, reply: replyingTo, note: noteMode })
      else draftsRef.current.delete(draftOwnerRef.current)
    }
    draftOwnerRef.current = next
    const draft = draftsRef.current.get(next)
    setNewMessage(draft?.text || '')
    setReplyingTo(draft?.reply || null)
    setNoteMode(draft?.note || false)
    setShowQuickReplies(false)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedConv?.id])

  useEffect(() => {
    conversationsRef.current = conversations
  }, [conversations])

  useEffect(() => {
    selectedConvRef.current = selectedConv
  }, [selectedConv])

  // The indicator belongs to the chat it came from.
  useEffect(() => {
    setContactTyping(false)
    setContactRecording(false)
    if (typingTimerRef.current) clearTimeout(typingTimerRef.current)
  }, [selectedConv?.id])

  // Media links are signed and expire within minutes, but a message stays on
  // screen for hours. Playing, reopening or downloading it after that failed
  // until the page was reloaded. These ask the server for a new link instead.
  const mediaRefreshRef = useRef<Map<string, { at: number; pending?: Promise<string | null> }>>(new Map())
  const refreshMediaUrl = (msg: Message): Promise<string | null> => {
    const entry = mediaRefreshRef.current.get(msg.id)
    if (entry?.pending) return entry.pending
    // At most one automatic refresh per message every 20s, so media that is
    // genuinely gone can't turn into a request loop.
    if (entry && Date.now() - entry.at < 20000) return Promise.resolve(null)

    const pending = api
      .get(`/conversations/${msg.conversation_id}/messages/${msg.id}/media-url`)
      .then((response) => {
        const fresh: string | undefined = response.data?.media_url
        if (!fresh) return null
        setMessages((prev) => prev.map((m) => (m.id === msg.id ? { ...m, media_url: fresh } : m)))
        setFailedMediaIds((current) => {
          if (!current[msg.id]) return current
          const { [msg.id]: _removed, ...rest } = current
          return rest
        })
        return fresh
      })
      .catch(() => null)
      .finally(() => {
        mediaRefreshRef.current.set(msg.id, { at: Date.now() })
      })
    mediaRefreshRef.current.set(msg.id, { at: Date.now(), pending })
    return pending
  }

  // Called when a media element fails to load. Returns true when a refresh
  // was started, in which case the element reloads once the URL changes.
  const retryMediaWithFreshUrl = (msg: Message): boolean => {
    if (!msg.media_url || msg.media_url.startsWith('data:') || msg.media_url === 'sent') return false
    const entry = mediaRefreshRef.current.get(msg.id)
    if (entry?.pending || (entry && Date.now() - entry.at < 20000)) return false
    void refreshMediaUrl(msg)
    return true
  }

  // Opens media in a new tab with a link that is guaranteed fresh. The tab is
  // opened synchronously (before the request) because browsers block popups
  // opened after an await.
  const openMedia = async (msg: Message) => {
    if (!msg.media_url) return
    if (msg.media_url.startsWith('data:')) {
      window.open(msg.media_url, '_blank')
      return
    }
    const tab = window.open('', '_blank')
    const fresh = (await refreshMediaUrlNow(msg)) || msg.media_url
    const href = `${process.env.NEXT_PUBLIC_API_URL}${fresh}`
    if (tab) tab.location.href = href
    else window.open(href, '_blank')
  }

  const downloadMedia = async (msg: Message) => {
    if (!msg.media_url) return
    if (msg.media_url.startsWith('data:')) {
      const link = document.createElement('a')
      link.href = msg.media_url
      link.download = msg.media_filename || msg.content || 'documento'
      link.click()
      return
    }
    const fresh = (await refreshMediaUrlNow(msg)) || msg.media_url
    const separator = fresh.includes('?') ? '&' : '?'
    const downloadName = msg.media_filename || msg.content || 'documento'
    const link = document.createElement('a')
    link.href = `${process.env.NEXT_PUBLIC_API_URL}${fresh}${separator}download=1&filename=${encodeURIComponent(downloadName)}`
    link.download = downloadName
    document.body.appendChild(link)
    link.click()
    link.remove()
  }

  // Like refreshMediaUrl but ignores the throttle: it is a direct user action.
  const refreshMediaUrlNow = async (msg: Message): Promise<string | null> => {
    mediaRefreshRef.current.delete(msg.id)
    return refreshMediaUrl(msg)
  }

  // Escape closes whatever overlay is open, innermost first. None of the
  // modals handled it, so keyboard users had no way out except tabbing to the
  // close button.
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return
      if (avatarPreview) setAvatarPreview(null)
      else if (pendingFile && !sendingFile) cancelPendingFile()
      else if (showTransferModal) setShowTransferModal(false)
      else if (showMentionModal) setShowMentionModal(false)
      else if (showCallModal) setShowCallModal(false)
      else if (contextMenu || conversationContextMenu) closeContextMenu()
      else if (showContactPanel && !isWideScreen) setShowContactPanel(false)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  })

  // Shrink the composer back after a send clears it.
  useEffect(() => {
    if (newMessage === '' && composerRef.current) composerRef.current.style.height = 'auto'
  }, [newMessage])

  // Leaving the page mid-recording used to leave the microphone capturing and
  // the timer running in the background.
  useEffect(() => {
    return () => {
      recordingCancelledRef.current = true
      if (recordingIntervalRef.current) clearInterval(recordingIntervalRef.current)
      try {
        mediaRecorderRef.current?.stream?.getTracks().forEach((track) => track.stop())
        if (mediaRecorderRef.current?.state === 'recording') mediaRecorderRef.current.stop()
      } catch {
        // recorder already torn down
      }
    }
  }, [])

  useEffect(() => {
    const handleNewMessage = async (data: Message) => {
      if (user?.role_slug === 'agent' || user?.role_slug === 'supervisor' || user?.role_slug === 'sales') {
        // The conversation is already visible to this agent/supervisor if it's already
        // loaded locally (the initial list fetch already applied visibility rules) —
        // skip the round-trip and only hit the API for a conversation we don't know yet.
        const knownLocally =
          selectedConv?.id === data.conversation_id ||
          conversationsRef.current.some((conversation) => conversation.id === data.conversation_id)

        if (!knownLocally) {
          try {
            await api.get(`/conversations/${data.conversation_id}`)
          } catch {
            setConversations((prev) => prev.filter((conversation) => conversation.id !== data.conversation_id))
            if (selectedConv?.id === data.conversation_id) {
              setSelectedConv(null)
              setMessages([])
            }
            fetchTabUnreadCounts()
            return
          }
        }
      }

      if (selectedConv && data.conversation_id === selectedConv.id) {
        // User is viewing this chat - add message and don't count as unread
        if (data.sender_type === 'user' && data.sender_id === user?.id) {
          setMessages((prev) => {
            const withoutTemp = prev.filter((m) => !m.id.startsWith('temp-'))
            const exists = withoutTemp.find((m) => m.id === data.id)
            if (exists) return withoutTemp
            return insertMessageInOrder(withoutTemp, data)
          })
        } else {
          setMessages((prev) => {
            const exists = prev.find((m) => m.id === data.id)
            if (exists) return prev
            return insertMessageInOrder(prev, data)
          })
        }
        scrollToBottom(data.sender_type === 'user')

        // The backend counts every inbound message as unread. Zeroing it only
        // in local state meant the next list refresh brought the badge back
        // (and kept inflating it), so tell the server it was read too.
        if (data.sender_type === 'contact') {
          api.post(`/conversations/${data.conversation_id}/read`)
            .then(() => fetchTabUnreadCounts())
            .catch(() => {})
        }

        // Update sidebar - no unread since user is viewing
        setConversations((prev) =>
          prev.map((c) =>
            c.id === data.conversation_id
              ? data.is_private
                ? { ...c, unread_count: 0 }
                : { ...c, last_message_preview: data.preview || data.content || '📎 Mídia', last_message_at: data.created_at, unread_count: 0 }
              : c
          )
        )
      } else {
        if (data.is_private) return
        // Message for another chat - update sidebar with unread count
        setConversations((prev) => {
          const exists = prev.find((c) => c.id === data.conversation_id)
          if (exists) {
            return prev.map((c) =>
              c.id === data.conversation_id
                ? { ...c, last_message_preview: data.preview || data.content || '📎 Mídia', last_message_at: data.created_at, unread_count: (c.unread_count || 0) + (data.sender_type === 'contact' ? 1 : 0) }
                : c
            )
          }
          // New conversation not in list - refetch. Deferred and routed
          // through the ref: this runs inside a state updater (which React may
          // invoke twice) and this listener only sees the filters from the
          // render that registered it.
          setTimeout(() => fetchConversationsRef.current(false), 0)
          return prev
        })

        // GlobalNotifications handles browser/toast/sound alerts for all app pages.
        fetchTabUnreadCounts()
      }
    }

    const handleMessageStatus = (data: { external_id: string; conversation_id: string; status: string }) => {
      if (selectedConv && data.conversation_id === selectedConv.id) {
        setMessages((prev) =>
          prev.map((m) =>
            m.id === data.external_id || (m as any).external_id === data.external_id
              ? { ...m, status: data.status }
              : m
          )
        )
      }
    }

    const handleTyping = (data: { conversation_id: string; is_typing: boolean; is_recording: boolean }) => {
      if (selectedConv && data.conversation_id === selectedConv.id) {
        setContactTyping(data.is_typing)
        setContactRecording(data.is_recording || false)
        // One timer for the last notice: an older one turned the indicator off
        // while the contact was still typing.
        if (typingTimerRef.current) clearTimeout(typingTimerRef.current)
        typingTimerRef.current = data.is_typing
          ? setTimeout(() => {
              setContactTyping(false)
              setContactRecording(false)
            }, 5000)
          : null
      }
    }

    // The backend announces transfers, assignments, closes and reopens with
    // this event, but nothing here listened to it — so the list and the
    // contact panel kept showing the previous attendant/team/status until a
    // full reload.
    const handleConversationUpdate = (data: any) => {
      if (!data?.id) return
      const patch: Partial<Conversation> = {}
      const fields = ['status', 'assigned_to', 'assigned_to_name', 'team_id', 'team_name', 'last_message_preview', 'last_message_at'] as const
      for (const field of fields) {
        // "in" rather than truthiness: null is a real value (unassigned).
        if (field in data) (patch as any)[field] = data[field] ?? undefined
      }
      setConversations((prev) => prev.map((c) => (c.id === data.id ? { ...c, ...patch } : c)))
      setSelectedConv((prev) => (prev && prev.id === data.id ? { ...prev, ...patch } : prev))

      // Who may see a conversation depends on its team and attendant, so a
      // reassignment can make it appear or disappear for this user.
      if ('assigned_to' in data || 'team_id' in data) {
        setTimeout(() => {
          fetchConversationsRef.current(false)
          fetchTabUnreadCountsRef.current()
        }, 300)
      }
    }

    const handleMessageDeleted = (data: { conversation_id: string; message_id: string }) => {
      if (selectedConv && data.conversation_id === selectedConv.id) {
        setMessages((prev) => prev.filter((m) => m.id !== data.message_id))
      }
    }

    wsService.on('message_deleted', handleMessageDeleted)
    wsService.on('new_message', handleNewMessage)
    wsService.on('message_status', handleMessageStatus)
    wsService.on('typing', handleTyping)
    wsService.on('conversation_update', handleConversationUpdate)
    return () => {
      wsService.off('message_deleted', handleMessageDeleted)
      wsService.off('new_message', handleNewMessage)
      wsService.off('message_status', handleMessageStatus)
      wsService.off('typing', handleTyping)
      wsService.off('conversation_update', handleConversationUpdate)
    }
  }, [selectedConv, user?.id, user?.role_slug])

  // offset > 0 appends the next page instead of replacing the list.
  const fetchConversations = async (showLoader = true, offset = 0) => {
    const loadingNextPage = offset > 0
    // A page fetch must not cancel (or be cancelled by) the periodic refresh
    // of the first page, since they serve different purposes.
    if (!loadingNextPage) conversationsAbortRef.current?.abort()
    const controller = new AbortController()
    if (!loadingNextPage) conversationsAbortRef.current = controller
    const requestId = loadingNextPage ? conversationsRequestRef.current : ++conversationsRequestRef.current
    if (loadingNextPage) setLoadingMoreConversations(true)
    else if (showLoader) setLoading(true)

    try {
      const params: any = {}
      const channelParam = channelFilter
      if (channelParam) params.channel = channelParam
      if (teamFilter) params.team_id = teamFilter
      if (mentionsFilter) params.mentions = 'true'

      // Tab filter
      if (!teamFilter && !mentionsFilter && filter === 'mine') params.assigned_to = user?.id
      if (!teamFilter && !mentionsFilter && filter === 'unassigned') params.unassigned = 'true'

      // Status dropdown filter overrides
      if (statusFilter && statusFilter !== 'all_status') {
        params.status = statusFilter
      }

      // Default: "Todas" and "Minhas" show only non-resolved
      if (filter === 'all' && !statusFilter) {
        params.status = 'open,in_progress,pending'
      }
      if (filter === 'mine' && !statusFilter) {
        params.status = 'open,in_progress,pending'
      }
      if (filter === 'unassigned' && !statusFilter) {
        params.status = 'open,in_progress,pending'
      }

      // all_status means no status filter
      if (statusFilter === 'all_status') {
        delete params.status
      }

      // Searched server-side: the list is capped, so filtering only what was
      // already loaded would never find the conversations past that cap.
      const term = search.trim()
      if (term) params.search = term

      // The periodic refresh re-fetches everything already loaded, so it
      // doesn't collapse a list the attendant paged through back to page one.
      const pageSize = term ? 100 : CONVERSATIONS_PAGE_SIZE
      params.limit = loadingNextPage
        ? pageSize
        : Math.min(Math.max(pageSize, conversationsRef.current.length), 500)
      if (loadingNextPage) params.offset = offset

      const response = await api.get('/conversations', { params, signal: controller.signal })
      if (loadingNextPage || requestId === conversationsRequestRef.current) {
        const nextConversations: Conversation[] = response.data.conversations || []
        setHasMoreConversations(nextConversations.length >= params.limit)
        if (loadingNextPage) {
          setConversations((prev) => {
            const known = new Set(prev.map((c) => c.id))
            return [...prev, ...nextConversations.filter((c) => !known.has(c.id))]
          })
        } else {
          setConversations(nextConversations)
        }
      }
    } catch (error: any) {
      if (error.name === 'CanceledError' || error.code === 'ERR_CANCELED') return
      console.error('Error fetching conversations:', error)
      if (loadingNextPage) toast.error('Não foi possível carregar mais conversas')
    } finally {
      if (loadingNextPage) setLoadingMoreConversations(false)
      else if (requestId === conversationsRequestRef.current) {
        setLoading(false)
      }
    }
  }

  const fetchTabUnreadCounts = async () => {
    const now = Date.now()
    if (tabCountsInFlightRef.current || now - lastTabCountsFetchRef.current < 3000) return
    tabCountsInFlightRef.current = true
    lastTabCountsFetchRef.current = now
    tabCountsAbortRef.current?.abort()
    const controller = new AbortController()
    tabCountsAbortRef.current = controller
    const requestId = ++tabCountsRequestRef.current

    try {
      const res = await api.get('/conversations/counts', { signal: controller.signal })
      if (requestId !== tabCountsRequestRef.current) return
      setTabUnreadCounts({
        mine: res.data.mine || 0,
        unassigned: res.data.unassigned || 0,
        all: res.data.all || 0,
      })
    } catch (error: any) {
      if (error.name === 'CanceledError' || error.code === 'ERR_CANCELED') return
    } finally {
      tabCountsInFlightRef.current = false
    }
  }

  const fetchUsers = async () => {
    try {
      const response = await api.get('/users')
      setUsers((response.data.users || []).filter((item: any) => item.is_active !== false))
    } catch {}
  }

  const fetchTeams = async () => {
    try {
      const response = await api.get('/teams')
      setTeams(response.data.teams || [])
    } catch {}
  }

  const fetchCompanies = async () => {
    try {
      const response = await api.get('/customer-companies')
      setCompanies(response.data.companies || [])
    } catch {}
  }

  const fetchQuickReplies = async () => {
    try {
      const response = await api.get('/quick-replies')
      setQuickReplies(response.data.quick_replies || [])
    } catch {}
  }

  const linkCompanyToConversation = async (companyId: string) => {
    if (!selectedConv) return
    try {
      await api.put(`/conversations/${selectedConv.id}/customer-company`, {
        customer_company_id: companyId || null,
      })
      const refreshed = await api.get(`/conversations/${selectedConv.id}`)
      const updated = refreshed.data as Conversation
      setSelectedConv(updated)
      setConversations((prev) => prev.map((conv) => (conv.id === selectedConv.id ? updated : conv)))
      await fetchConversations()
      toast.success(companyId ? 'Empresa vinculada ao atendimento' : 'Empresa removida do atendimento')
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao vincular empresa')
    }
  }

  // Auto-refresh messages when chat is open (fallback for WebSocket)
  useEffect(() => {
    if (!selectedConv) return

    const interval = setInterval(async () => {
      const now = Date.now()
      if (now < messagesErrorUntilRef.current) return
      if (messagesInFlightRef.current || now - lastMessagesFetchRef.current < 2500) return
      messagesInFlightRef.current = true
      lastMessagesFetchRef.current = now
      // Compared by conversation instead of bumping messagesRequestRef: that
      // counter also guards "load older messages", so every poll silently
      // discarded an in-flight history load and left its button stuck.
      const polledConversationId = selectedConv.id
      try {
        const [messagesResponse, conversationResponse] = await Promise.all([
          api.get(`/conversations/${polledConversationId}/messages`, { params: { limit: 80 } }),
          api.get(`/conversations/${polledConversationId}`),
        ])
        const newMessages: Message[] = messagesResponse.data.messages || []
        if (selectedConvRef.current?.id !== polledConversationId) return
        messagesErrorUntilRef.current = 0
        const latestConversation = conversationResponse.data as Conversation
        setSelectedConv((current) => current?.id === polledConversationId ? { ...current, ...latestConversation } : current)
        setConversations((current) => current.map((conversation) => conversation.id === polledConversationId ? { ...conversation, ...latestConversation, unread_count: 0 } : conversation))
        setMessages((prev) => {
          // Merge rather than replace. Replacing the list with the latest 80
          // threw away any older history the attendant had scrolled back to
          // load, along with unsent optimistic bubbles.
          const byId = new Map(prev.map((m) => [m.id, m]))
          let changed = false
          for (const incoming of newMessages) {
            const existing = byId.get(incoming.id)
            if (!existing) {
              byId.set(incoming.id, incoming)
              changed = true
              // The server copy of something we sent replaces its optimistic
              // bubble, which would otherwise be shown twice.
              if (incoming.sender_type === 'user' && incoming.sender_id === user?.id) {
                for (const [id, message] of Array.from(byId.entries())) {
                  if (id.startsWith('temp-') && message.message_type === incoming.message_type) byId.delete(id)
                }
              }
            } else if (existing.status !== incoming.status) {
              byId.set(incoming.id, { ...existing, ...incoming })
              changed = true
            }
          }
          if (!changed) return prev
          return Array.from(byId.values()).sort(
            (a, b) => new Date(a.created_at).getTime() - new Date(b.created_at).getTime()
          )
        })
      } catch (error: any) {
        if (error.response?.status >= 500) {
          messagesErrorUntilRef.current = Date.now() + 10000
        }
      } finally {
        messagesInFlightRef.current = false
      }
    }, 4000)

    return () => clearInterval(interval)
  }, [selectedConv?.id])

  // The interval and the WebSocket listener are registered once, so calling
  // fetchConversations directly from them used the filters from the render
  // that created them: switch team (or channel, or mentions) and, after 30s,
  // the list silently flipped back to the old selection. They go through
  // these refs, which always point at the latest render's functions.
  const fetchConversationsRef = useRef(fetchConversations)
  const fetchTabUnreadCountsRef = useRef(fetchTabUnreadCounts)
  useEffect(() => {
    fetchConversationsRef.current = fetchConversations
    fetchTabUnreadCountsRef.current = fetchTabUnreadCounts
  })

  // Auto-refresh conversation list
  useEffect(() => {
    const interval = setInterval(() => {
      fetchConversationsRef.current(false)
      fetchTabUnreadCountsRef.current()
    }, 10000) // WebSocket is primary; polling keeps list state fresh when a proxy drops events.

    return () => clearInterval(interval)
  }, [])

  const selectConversation = async (conv: Conversation) => {
    setSelectedConv(conv)
    setShowResolvedScreen(false)
    setMessages([])
    messagesErrorUntilRef.current = 0
    messagesAbortRef.current?.abort()
    if (selectedConv) wsService.leaveConversation(selectedConv.id)
    wsService.joinConversation(conv.id)

    // Mark as read in backend
    if (conv.unread_count > 0) {
      api.post(`/conversations/${conv.id}/read`).catch(() => {})
    }

    // Update local state immediately
    setConversations((prev) =>
      prev.map((c) => (c.id === conv.id ? { ...c, unread_count: 0 } : c))
    )

    const controller = new AbortController()
    messagesAbortRef.current = controller
    const requestId = ++messagesRequestRef.current
    messagesInFlightRef.current = true
    setMessagesLoading(true)
    setLoadingMore(false)
    lastMessagesFetchRef.current = Date.now()
    try {
      const response = await api.get(`/conversations/${conv.id}/messages`, { params: { limit: 80 }, signal: controller.signal })
      if (requestId !== messagesRequestRef.current) return
      messagesErrorUntilRef.current = 0
      const fetchedMessages: Message[] = response.data.messages || []
      setMessages(fetchedMessages)
      setMessagesOffset(0)
      setHasMoreMessages(fetchedMessages.length === 80)
      scrollToBottom()
    } catch (error: any) {
      if (error.name === 'CanceledError' || error.code === 'ERR_CANCELED') return
      if (error.response?.status >= 500) {
        messagesErrorUntilRef.current = Date.now() + 10000
      }
      console.error('Error fetching messages:', error)
    } finally {
      messagesInFlightRef.current = false
      if (requestId === messagesRequestRef.current) {
        setMessagesLoading(false)
      }
    }
  }

  const loadOlderMessages = async () => {
    if (!selectedConv || loadingMore) return
    // Snapshot which conversation/request this belongs to. If the user
    // switches chats before this resolves, selectConversation() bumps
    // messagesRequestRef, so the stale result below is discarded instead of
    // being prepended onto whatever conversation is now on screen.
    const conversationId = selectedConv.id
    const requestId = messagesRequestRef.current
    setLoadingMore(true)
    try {
      const newOffset = messagesOffset + 80
      const response = await api.get(`/conversations/${conversationId}/messages`, { params: { limit: 80, offset: newOffset } })
      if (requestId !== messagesRequestRef.current) return
      const olderMessages: Message[] = response.data.messages || []
      if (olderMessages.length > 0) {
        // Paging is by offset from the newest message, so anything that
        // arrived while this loaded shifts the window and returns rows that
        // are already on screen.
        setMessages((prev) => {
          const known = new Set(prev.map((m) => m.id))
          return [...olderMessages.filter((m) => !known.has(m.id)), ...prev]
        })
        setMessagesOffset(newOffset)
      }
      if (olderMessages.length < 80) {
        setHasMoreMessages(false)
      }
    } catch {
      toast.error('Não foi possível carregar mensagens anteriores')
    } finally {
      // Always released. Skipping this when the request was superseded left
      // the button on "Carregando…" permanently, even across other chats.
      setLoadingMore(false)
    }
  }

  const sendMessage = async (e?: React.FormEvent) => {
    e?.preventDefault()
    if (!newMessage.trim() || !selectedConv) return

    const conversationId = selectedConv.id
    const isNote = noteMode
    const tempId = `temp-${Date.now()}`
    const optimisticMsg: Message = {
      id: tempId,
      conversation_id: conversationId,
      sender_type: 'user',
      sender_id: user?.id,
      sender_name: user?.name,
      content: newMessage,
      message_type: 'text',
      status: 'sent',
      is_private: isNote,
      reply_to_content: replyingTo?.content || undefined,
      reply_to_sender: replyingTo ? (replyingTo.sender_type === 'user' ? 'Você' : replyingTo.sender_type === 'contact' ? replyingTo.sender_name || 'Contato' : 'Assistente') : undefined,
      created_at: new Date().toISOString(),
    }

    setMessages((prev) => [...prev, optimisticMsg])
    const msgContent = newMessage
    const quotedMessage = replyingTo
    setNewMessage('')
    setReplyingTo(null)
    setNoteMode(false)
    scrollToBottom()

    try {
      await api.post(`/conversations/${conversationId}/messages/text`, {
        content: msgContent,
        is_private: isNote,
        reply_to_id: quotedMessage?.id || null,
      })
    } catch (error: any) {
      // Show the server's reason (e.g. channel unavailable) rather than a
      // generic message, and give the text back so it isn't lost.
      toast.error(error.response?.data?.error || 'Erro ao enviar mensagem')
      setMessages((prev) => prev.filter((m) => m.id !== tempId))
      if (selectedConvRef.current?.id !== conversationId) {
        // Another chat is open by now: the text goes back to its own.
        if (!draftsRef.current.has(conversationId)) {
          draftsRef.current.set(conversationId, { text: msgContent, reply: quotedMessage, note: isNote })
        }
        return
      }
      setNewMessage((current) => (current.trim() ? current : msgContent))
      if (quotedMessage) setReplyingTo(quotedMessage)
      setNoteMode(isNote)
    }
  }

  // File upload
  const handleFileUpload = async (e: React.ChangeEvent<HTMLInputElement>, type: string) => {
    const file = e.target.files?.[0]
    if (!file || !selectedConv) return
    if (file.size > MAX_UPLOAD_BYTES) {
      toast.error(`Arquivo maior que o limite de ${MAX_UPLOAD_BYTES / 1024 / 1024} MB`)
      e.target.value = ''
      return
    }

    // Show preview modal (same as drag/drop)
    const preview = file.type.startsWith('image/') ? URL.createObjectURL(file) : ''
    setPendingFile({ file, preview, type })
    setPendingCaption('')

    setShowAttachMenu(false)
    if (fileInputRef.current) fileInputRef.current.value = ''
  }

  // Audio recording
  const stopRecordingLevelMeter = () => {
    if (recordingLevelIntervalRef.current) {
      clearInterval(recordingLevelIntervalRef.current)
      recordingLevelIntervalRef.current = null
    }
    if (recordingAudioCtxRef.current) {
      recordingAudioCtxRef.current.close().catch(() => {})
      recordingAudioCtxRef.current = null
    }
  }

  const startRecording = async () => {
    if (!selectedConv) return
    try {
      const stream = await navigator.mediaDevices.getUserMedia({ audio: true })
      const mediaRecorder = new MediaRecorder(stream)
      mediaRecorderRef.current = mediaRecorder
      audioChunksRef.current = []
      recordingCancelledRef.current = false
      // The audio belongs to the chat it was recorded in, even if the
      // attendant switches away before releasing the button.
      recordingConversationIdRef.current = selectedConv.id

      mediaRecorder.ondataavailable = (event) => {
        // stop() still delivers one final chunk asynchronously, after
        // cancelRecording() has already run — check the cancel flag here
        // (not just clear the array in cancelRecording) or that last chunk
        // silently slips back in and gets sent anyway.
        if (recordingCancelledRef.current) return
        audioChunksRef.current.push(event.data)
      }

      mediaRecorder.onstop = async () => {
        stream.getTracks().forEach((track) => track.stop())
        stopRecordingLevelMeter()
        if (recordingCancelledRef.current) {
          audioChunksRef.current = []
          return
        }
        const audioBlob = new Blob(audioChunksRef.current, { type: 'audio/ogg' })
        await sendAudioMessage(audioBlob, recordingConversationIdRef.current)
      }

      mediaRecorder.start()
      setIsRecording(true)
      setRecordingTime(0)
      setRecordingLevels([])

      recordingIntervalRef.current = setInterval(() => {
        setRecordingTime((prev) => prev + 1)
      }, 1000)

      // Live waveform while recording — analyse the mic input volume and
      // keep a rolling window of samples, like WhatsApp's recording bar.
      try {
        const AudioCtx = window.AudioContext || (window as any).webkitAudioContext
        if (AudioCtx) {
          const audioCtx: AudioContext = new AudioCtx()
          const source = audioCtx.createMediaStreamSource(stream)
          const analyser = audioCtx.createAnalyser()
          analyser.fftSize = 256
          source.connect(analyser)
          recordingAudioCtxRef.current = audioCtx
          const dataArray = new Uint8Array(analyser.frequencyBinCount)

          recordingLevelIntervalRef.current = setInterval(() => {
            analyser.getByteTimeDomainData(dataArray)
            let sumSquares = 0
            for (let i = 0; i < dataArray.length; i++) {
              const normalized = (dataArray[i] - 128) / 128
              sumSquares += normalized * normalized
            }
            const rms = Math.sqrt(sumSquares / dataArray.length)
            const level = Math.max(0.06, Math.min(1, rms * 4))
            setRecordingLevels((prev) => {
              const next = [...prev, level]
              return next.length > RECORDING_WAVEFORM_BARS ? next.slice(next.length - RECORDING_WAVEFORM_BARS) : next
            })
          }, 100)
        }
      } catch {
        // The live waveform is a visual nicety — recording itself doesn't depend on it.
      }
    } catch {
      toast.error('Não foi possível acessar o microfone')
    }
  }

  const stopRecording = () => {
    if (mediaRecorderRef.current && isRecording) {
      mediaRecorderRef.current.stop()
      setIsRecording(false)
      if (recordingIntervalRef.current) {
        clearInterval(recordingIntervalRef.current)
      }
    }
  }

  const cancelRecording = () => {
    if (mediaRecorderRef.current && isRecording) {
      recordingCancelledRef.current = true
      mediaRecorderRef.current.stop()
      audioChunksRef.current = []
      setIsRecording(false)
      if (recordingIntervalRef.current) {
        clearInterval(recordingIntervalRef.current)
      }
      stopRecordingLevelMeter()
    }
  }

  // targetConversationId is captured when recording starts. Without it the
  // onstop callback used the conversation from the render that began the
  // recording while the optimistic bubble used the current one, so switching
  // chats mid-recording sent the audio to the old chat and drew it in the new.
  const sendAudioMessage = async (audioBlob: Blob, targetConversationId?: string) => {
    const conversationId = targetConversationId || selectedConv?.id
    if (!conversationId || audioBlob.size === 0) return

    // reader.onloadend runs asynchronously, after this function has already
    // returned — a try/catch around the FileReader setup (as this used to
    // have) never sees exceptions thrown inside that callback, so a failed
    // send silently showed nothing to the attendant. The try/catch has to
    // wrap the actual await inside onloadend itself.
    const reader = new FileReader()
    reader.readAsDataURL(audioBlob)
    reader.onloadend = async () => {
      const base64Audio = reader.result as string

      try {
        const { data: sent } = await api.post(`/conversations/${conversationId}/messages/audio`, {
          audio_base64: base64Audio,
        })

        // Show optimistic message
        const optimisticMsg: Message = {
          id: sent.id,
          conversation_id: conversationId,
          sender_type: 'user',
          sender_id: user?.id,
          sender_name: user?.name,
          content: '🎵 Áudio',
          message_type: 'audio',
          media_url: base64Audio,
          status: 'sent',
          is_private: false,
          created_at: new Date().toISOString(),
        }
        // Only draw the bubble if that conversation is still on screen.
        if (selectedConvRef.current?.id === conversationId) {
          setMessages((prev) => (prev.some((m) => m.id === sent.id) ? prev : [...prev, optimisticMsg]))
          scrollToBottom()
        }
        toast.success('Áudio enviado')
      } catch (error: any) {
        toast.error(error.response?.data?.error || 'Erro ao enviar áudio')
      }
    }
  }

  // Transfer conversation
  // Status is only useful if it informs the decision: transferring to someone
  // who is busy or has the system closed is allowed, but not by accident.
  const requestTransferToUser = (target: UserItem) => {
    const presence = presenceOf(target)
    if (presence !== 'online') {
      const reason = presence === 'busy' ? 'está ocupado(a)' : 'está offline e só verá a conversa quando entrar'
      if (!confirm(`${target.name} ${reason}. Transferir mesmo assim?`)) return
    }
    transferToUser(target.id)
  }

  // Changes only these fields of the open chat. While the request was running,
  // the server may have announced a new status or attendant, or the user may
  // have opened another chat; writing the old copy back undid that.
  const patchSelectedConv = (id: string, patch: Partial<Conversation>) =>
    setSelectedConv((prev) => (prev?.id === id ? { ...prev, ...patch } : prev))

  const transferToUser = async (userId: string) => {
    if (!selectedConv) return
    const selectedUser = users.find((u) => u.id === userId)
    try {
      await api.post(`/conversations/${selectedConv.id}/transfer`, { user_id: userId })
      toast.success('Conversa transferida')
      patchSelectedConv(selectedConv.id, {
        assigned_to: userId,
        assigned_to_name: selectedUser?.name || 'Atendente selecionado',
        status: 'in_progress',
      })
      setShowTransferModal(false)
      fetchConversations()
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao transferir')
    }
  }

  const transferToTeam = async (teamId: string) => {
    if (!selectedConv) return
    const selectedTeam = teams.find((t) => t.id === teamId)
    try {
      await api.post(`/conversations/${selectedConv.id}/transfer`, { team_id: teamId })
      toast.success('Conversa transferida para o time')
      patchSelectedConv(selectedConv.id, { team_id: teamId, team_name: selectedTeam?.name || 'Time selecionado' })
      setShowTransferModal(false)
      fetchConversations()
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao transferir')
    }
  }

  // Assign to me
  const assignToMe = async () => {
    if (!selectedConv) return
    // Optimistic update
    const prevConv = selectedConv
    setSelectedConv((prev) => prev ? { ...prev, assigned_to: user?.id, assigned_to_name: user?.name, status: 'in_progress' } : null)
    try {
      await api.post(`/conversations/${selectedConv.id}/assign`, { user_id: user?.id })
      toast.success('Conversa atribuída a você')
      fetchConversations()
    } catch (error: any) {
      setSelectedConv(prevConv)
      toast.error(error.response?.data?.error || 'Erro ao atribuir')
      if (error.response?.status === 409) fetchConversations()
    }
  }

  // Unassign conversation
  const unassignConversation = async () => {
    if (!selectedConv) return
    // Optimistic update
    const prevConv = selectedConv
    setSelectedConv((prev) => prev ? { ...prev, assigned_to: undefined, assigned_to_name: undefined, status: 'open' } : null)
    try {
      await api.post(`/conversations/${selectedConv.id}/unassign`)
      toast.success('Conversa desatribuída')
      fetchConversations()
    } catch {
      setSelectedConv(prevConv)
      toast.error('Erro ao desatribuir')
    }
  }

  // Resolve conversation
  const resolveConversation = async () => {
    if (!selectedConv) return
    // Optimistic update
    const prevConv = selectedConv
    setSelectedConv((prev) => prev ? { ...prev, status: 'resolved' } : null)
    try {
      await api.post(`/conversations/${selectedConv.id}/close`)
      toast.success('Conversa resolvida')
      setShowResolvedScreen(true)
      fetchConversations()
    } catch {
      setSelectedConv(prevConv)
      toast.error('Erro ao resolver')
    }
  }

  // Reopen conversation
  const reopenConversation = async () => {
    if (!selectedConv) return
    try {
      await api.post(`/conversations/${selectedConv.id}/reopen`)
      toast.success('Conversa reaberta')
      patchSelectedConv(selectedConv.id, { status: 'open' })
      setShowResolvedScreen(false)
      fetchConversations()
    } catch (error: any) {
      toast.error(error?.response?.data?.error || 'Erro ao reabrir')
    }
  }

  const blockSelectedContact = async () => {
    if (!selectedConv?.contact_id) return
    if (!confirm(`Bloquear ${selectedConv.contact_name || selectedConv.contact_phone}? Novas mensagens deste contato serão ignoradas.`)) return
    try {
      await api.post(`/contacts/${selectedConv.contact_id}/block`)
      setShowConversationMenu(false)
      toast.success('Contato bloqueado')
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao bloquear contato')
    }
  }

  const unlinkGlpiCnpj = async () => {
    if (!selectedConv?.contact_id) return
    if (!confirm(`Desvincular o CNPJ ${selectedConv.glpi_cnpj || ''} deste contato? O bot voltará a perguntar o CNPJ na próxima vez.`)) return
    try {
      await api.post(`/contacts/${selectedConv.contact_id}/unlink-glpi`)
      setShowConversationMenu(false)
      setSelectedConv((prev) => (prev ? { ...prev, glpi_cnpj: undefined, glpi_entity_name: undefined } : prev))
      setConversations((prev) =>
        prev.map((c) =>
          c.id === selectedConv.id ? { ...c, glpi_cnpj: undefined, glpi_entity_name: undefined } : c
        )
      )
      toast.success('CNPJ desvinculado')
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao desvincular CNPJ')
    }
  }

  // Mention user
  const mentionUser = (userName: string) => {
    // Mentioning a colleague is for the team, never for the customer.
    setNoteMode(true)
    setReplyingTo(null)
    setNewMessage((prev) => prev + (prev && !/\s$/.test(prev) ? ' ' : '') + `@${userName} `)
    setShowMentionModal(false)
    setTimeout(() => composerRef.current?.focus(), 0)
  }

  const makeCall = async () => {
    setShowCallModal(false)
  }

  // force=false is for messages arriving from the contact: if the attendant
  // has scrolled up to read earlier history, yanking them back to the bottom
  // on every incoming message made that impossible.
  const scrollToBottom = (force = true) => {
    setTimeout(() => {
      const end = messagesEndRef.current
      if (!end) return
      if (!force) {
        const container = end.parentElement
        if (container && container.scrollHeight - container.scrollTop - container.clientHeight > 250) return
      }
      end.scrollIntoView({ behavior: 'smooth' })
    }, 100)
  }

  const getStatusIcon = (status: string) => {
    switch (status) {
      case 'read':
        return <CheckCheck size={14} className="text-blue-500" />
      case 'delivered':
        return <CheckCheck size={14} className="text-gray-400" />
      case 'failed':
        return <span title="Não foi entregue ao cliente" className="inline-flex items-center gap-1 text-[11px] font-medium text-red-600"><AlertCircle size={14} /> Não entregue</span>
      default:
        return <Check size={14} className="text-gray-400" />
    }
  }

  const formatTime = (dateStr: string) => {
    if (!dateStr) return ''
    const date = new Date(dateStr)
    return date.toLocaleTimeString('pt-BR', { hour: '2-digit', minute: '2-digit' })
  }

  const unassignTeam = async () => {
    if (!selectedConv) return
    try {
      await api.post(`/conversations/${selectedConv.id}/transfer`, { clear_team: true })
      toast.success('Time desatribuido')
      patchSelectedConv(selectedConv.id, { team_id: undefined, team_name: undefined })
      fetchConversations()
    } catch {
      toast.error('Erro ao desatribuir time')
    }
  }

  const resolveAvatar = (url?: string) => {
    if (!url) return ''
    return url.startsWith('/') ? `${process.env.NEXT_PUBLIC_API_URL}${url}` : url
  }

  const formatRecordingTime = (seconds: number) => {
    const m = Math.floor(seconds / 60)
    const s = seconds % 60
    return `${m.toString().padStart(2, '0')}:${s.toString().padStart(2, '0')}`
  }

  // Handle paste (Ctrl+V) with files
  const handlePaste = (e: React.ClipboardEvent) => {
    const items = e.clipboardData?.items
    if (!items || !selectedConv) return
    // Excel and Word put the text and a picture of it on the clipboard.
    if (e.clipboardData.getData('text/plain').trim()) return

    for (let i = 0; i < items.length; i++) {
      const item = items[i]
      if (item.type.startsWith('image/') || item.type.startsWith('video/') || item.type.startsWith('audio/') || item.type.startsWith('application/')) {
        e.preventDefault()
        const file = item.getAsFile()
        if (file) {
          sendFileToChat(file)
        }
        return
      }
    }
  }

  // Handle drag & drop
  const handleDragOver = (e: React.DragEvent) => {
    e.preventDefault()
    setIsDragging(true)
  }

  const handleDragLeave = (e: React.DragEvent) => {
    e.preventDefault()
    setIsDragging(false)
  }

  const handleDrop = (e: React.DragEvent) => {
    e.preventDefault()
    setIsDragging(false)
    if (!selectedConv) return

    const files = e.dataTransfer?.files
    if (files && files.length > 0) {
      sendFileToChat(files[0])
    }
  }

  // Send file from paste/drop - show preview first
  const sendFileToChat = (file: File) => {
    if (!selectedConv) return
    if (selectedConv.channel_type === 'email') {
      toast.error('Conversas de e-mail aceitam apenas texto')
      return
    }
    if (file.size > MAX_UPLOAD_BYTES) {
      toast.error(`Arquivo maior que o limite de ${MAX_UPLOAD_BYTES / 1024 / 1024} MB`)
      return
    }

    let mediaType = 'document'
    if (file.type.startsWith('image/')) mediaType = 'image'
    else if (file.type.startsWith('video/')) mediaType = 'video'
    else if (file.type.startsWith('audio/')) mediaType = 'audio'

    const preview = file.type.startsWith('image/') ? URL.createObjectURL(file) : ''
    setPendingFile({ file, preview, type: mediaType })
    setPendingCaption('')
  }

  // Confirm and send the pending file
  const confirmSendFile = async () => {
    // The modal stays open until the upload finishes, so without this guard a
    // second click (or Enter) uploaded the same file again.
    if (!pendingFile || !selectedConv || sendingFile) return

    const file = pendingFile.file
    const fileType = pendingFile.type
    const caption = pendingCaption
    const conversationId = selectedConv.id

    setSendingFile(true)
    try {
      const base64File = await new Promise<string>((resolve, reject) => {
        const reader = new FileReader()
        reader.onload = () => resolve(reader.result as string)
        reader.onerror = () => reject(new Error('Não foi possível ler o arquivo'))
        reader.readAsDataURL(file)
      })

      const { data: sent } = await api.post(`/conversations/${conversationId}/messages/media`, {
        media_base64: base64File,
        media_type: fileType,
        file_name: file.name,
        caption,
      })

      // The preview URL is released on success too, not just on cancel.
      if (pendingFile.preview) URL.revokeObjectURL(pendingFile.preview)
      setPendingFile(null)
      setPendingCaption('')

      if (selectedConvRef.current?.id === conversationId) {
        const optimisticMsg: Message = {
          id: sent.id,
          conversation_id: conversationId,
          sender_type: 'user',
          sender_id: user?.id,
          sender_name: user?.name,
          content: caption || file.name,
          message_type: fileType,
          media_url: base64File,
          media_filename: file.name,
          status: 'sent',
          is_private: false,
          created_at: new Date().toISOString(),
        }
        setMessages((prev) => (prev.some((m) => m.id === sent.id) ? prev : [...prev, optimisticMsg]))
        scrollToBottom()
      }
      toast.success('Arquivo enviado')
    } catch (error: any) {
      // The file and caption stay in the modal so a failed send can simply
      // be retried instead of having to pick the file again.
      toast.error(error.response?.data?.error || error.message || 'Erro ao enviar arquivo')
    } finally {
      setSendingFile(false)
    }
  }

  const cancelPendingFile = () => {
    if (sendingFile) return
    if (pendingFile?.preview) URL.revokeObjectURL(pendingFile.preview)
    setPendingFile(null)
    setPendingCaption('')
  }

  // Context menu (right click on message)
  // Keeps a menu opened near the screen edge fully visible.
  const clampMenuPosition = (x: number, y: number) => ({
    x: Math.max(8, Math.min(x, window.innerWidth - 230)),
    y: Math.max(8, Math.min(y, window.innerHeight - 320)),
  })

  const handleMessageContextMenu = (e: React.MouseEvent, msg: Message) => {
    e.preventDefault()
    setConversationContextMenu(null)
    setContextMenu({ ...clampMenuPosition(e.clientX, e.clientY), message: msg })
  }

  const handleConversationContextMenu = (e: React.MouseEvent, conversation: Conversation) => {
    e.preventDefault()
    setContextMenu(null)
    setConversationContextMenu({ ...clampMenuPosition(e.clientX, e.clientY), conversation })
  }

  // iOS Safari never fires "contextmenu" on a long press, so on a phone these
  // menus (archive, transfer, reply, delete) could not be reached at all.
  const longPressTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const longPressHandlers = (open: (x: number, y: number) => void) => ({
    onTouchStart: (e: React.TouchEvent) => {
      const touch = e.touches[0]
      longPressTimerRef.current = setTimeout(() => open(touch.clientX, touch.clientY), 500)
    },
    onTouchEnd: () => {
      if (longPressTimerRef.current) clearTimeout(longPressTimerRef.current)
    },
    onTouchMove: () => {
      if (longPressTimerRef.current) clearTimeout(longPressTimerRef.current)
    },
  })

  const closeContextMenu = () => {
    setContextMenu(null)
    setConversationContextMenu(null)
  }

  // Reply to message
  const replyToMessage = (msg: Message) => {
    setReplyingTo(msg)
    setContextMenu(null)
  }

  // Delete message
  const deleteMessage = async (msg: Message) => {
    setContextMenu(null)
    if (!confirm('Apagar esta mensagem do sistema? No aparelho do cliente ela continua.')) return

    try {
      await api.delete(`/conversations/${msg.conversation_id}/messages/${msg.id}`)
      setMessages((prev) => prev.filter((m) => m.id !== msg.id))
      toast.success('Mensagem apagada')
    } catch {
      toast.error('Erro ao apagar mensagem')
    }
  }

  const archiveConversationFromMenu = async (conversation: Conversation) => {
    closeContextMenu()
    if (!confirm('Encerrar este atendimento? Ele sai da lista de abertos e o histórico é mantido. Se houver mensagem automática de encerramento, o cliente vai recebê-la.')) return

    try {
      await api.post(`/conversations/${conversation.id}/close`)
      setConversations((prev) => prev.filter((c) => c.id !== conversation.id))
      if (selectedConv?.id === conversation.id) {
        setSelectedConv(null)
        setMessages([])
      }
      fetchTabUnreadCounts()
      toast.success('Atendimento encerrado')
    } catch {
      toast.error('Erro ao encerrar atendimento')
    }
  }

  const markConversationUnreadFromMenu = async (conversation: Conversation) => {
    closeContextMenu()
    try {
      const response = await api.post(`/conversations/${conversation.id}/unread`)
      const unreadCount = response.data.unread_count || 0
      setConversations((prev) =>
        prev.map((c) => (c.id === conversation.id ? { ...c, unread_count: unreadCount } : c))
      )
      patchSelectedConv(conversation.id, { unread_count: unreadCount })
      fetchTabUnreadCounts()
      toast.success('Chat marcado como nao lido')
    } catch {
      toast.error('Erro ao marcar como nao lido')
    }
  }

  const transferConversationFromMenuToUser = async (conversation: Conversation, userId: string) => {
    const selectedUser = users.find((u) => u.id === userId)
    closeContextMenu()
    try {
      await api.post(`/conversations/${conversation.id}/transfer`, { user_id: userId })
      setConversations((prev) =>
        prev.map((c) =>
          c.id === conversation.id
            ? { ...c, assigned_to: userId, assigned_to_name: selectedUser?.name || 'Atendente selecionado', status: 'in_progress' }
            : c
        )
      )
      patchSelectedConv(conversation.id, { assigned_to: userId, assigned_to_name: selectedUser?.name || 'Atendente selecionado', status: 'in_progress' })
      toast.success('Chat transferido')
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao transferir')
    }
  }

  const transferConversationFromMenuToTeam = async (conversation: Conversation, teamId: string) => {
    const selectedTeam = teams.find((t) => t.id === teamId)
    closeContextMenu()
    try {
      await api.post(`/conversations/${conversation.id}/transfer`, { team_id: teamId })
      setConversations((prev) =>
        prev.map((c) =>
          c.id === conversation.id
            ? { ...c, team_id: teamId, team_name: selectedTeam?.name || 'Time selecionado' }
            : c
        )
      )
      patchSelectedConv(conversation.id, { team_id: teamId, team_name: selectedTeam?.name || 'Time selecionado' })
      toast.success('Chat transferido para o time')
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao transferir')
    }
  }

  return (
    <div className="conversation-shell app-surface flex h-[calc(100dvh-3.5rem)] min-h-0 overflow-hidden md:h-screen">
      {/* Conversation List */}
      <div className={clsx(
        'min-h-0 w-full flex-shrink-0 border-r border-slate-800 bg-white dark:bg-[#081525] flex-col md:flex md:w-[390px]',
        selectedConv ? 'hidden' : 'flex'
      )}>
        <div className="border-b border-slate-800 p-4">
          <div className="mb-3 flex items-center justify-between">
            <h2 className="text-xl font-semibold tracking-tight text-gray-900 dark:text-white">Conversas</h2>
            <span className="rounded-full bg-cyan-400/10 px-2 py-1 text-[11px] font-semibold text-cyan-300">{conversations.length}</span>
          </div>
          <div className="relative mb-3">
            <Search size={16} className="absolute left-3 top-1/2 -translate-y-1/2 text-gray-400" />
            <input
              type="text"
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              placeholder="Buscar conversa..."
              className="w-full rounded-xl border border-slate-700 bg-slate-50 dark:bg-slate-900/80 py-2.5 pl-9 pr-3 text-sm text-slate-200 outline-none placeholder:text-slate-500 focus:border-cyan-400"
            />
          </div>
          <div className="flex flex-wrap gap-1">
            {[
              { id: 'mine', label: 'Minhas' },
              { id: 'unassigned', label: 'Não atribuídas' },
              { id: 'all', label: 'Todas' },
            ].map((f) => {
              const tabUnread = tabUnreadCounts[f.id as keyof typeof tabUnreadCounts] || 0

              return (
                <button
                  key={f.id}
                  onClick={() => setFilter(f.id)}
                  className={clsx(
                    'px-3 py-1.5 text-xs font-medium rounded-md transition-colors flex items-center gap-1.5',
                    filter === f.id ? 'bg-cyan-400/15 text-cyan-200' : 'text-slate-400 hover:bg-white/5 hover:text-white'
                  )}
                >
                  {f.label}
                  {tabUnread > 0 && (
                    <span className="inline-flex items-center justify-center min-w-[18px] h-[18px] px-1 bg-primary-600 text-white text-[10px] font-bold rounded-full">
                      {tabUnread > 99 ? '99+' : tabUnread}
                    </span>
                  )}
                </button>
              )
            })}
          </div>
          {/* Status filter */}
          <select
            value={statusFilter}
            onChange={(e) => setStatusFilter(e.target.value)}
            className="mt-2 w-full rounded-xl border border-slate-700 bg-slate-50 dark:bg-slate-900/80 px-2 py-2 text-xs text-slate-300 outline-none focus:border-cyan-400"
          >
            <option value="">Filtrar por status...</option>
            <option value="open">🟢 Abertos</option>
            <option value="in_progress">🔵 Em atendimento</option>
            <option value="pending">🟡 Pendentes</option>
            <option value="resolved">✅ Resolvidos</option>
            <option value="all_status">📋 Todos os status</option>
          </select>
        </div>

        <div className="min-h-0 flex-1 overflow-y-auto">
          {loading ? (
            <LoadingState label="Carregando conversas..." />
          ) : (
            <>
              {conversations.map((conv) => (
                <button
                  key={conv.id}
                  onClick={() => {
                    setConversationContextMenu(null)
                    selectConversation(conv)
                  }}
                  onContextMenu={(e) => handleConversationContextMenu(e, conv)}
                  {...longPressHandlers((x, y) => {
                    setContextMenu(null)
                    setConversationContextMenu({ ...clampMenuPosition(x, y), conversation: conv })
                  })}
                  className={clsx(
                    'w-full border-b border-slate-800/80 p-4 flex items-start gap-3 text-left transition-colors hover:bg-white/[0.04]',
                    selectedConv?.id === conv.id && 'border-l-2 border-l-cyan-400 bg-cyan-400/[0.08]'
                  )}
                >
                  <div className="flex h-10 w-10 flex-shrink-0 items-center justify-center overflow-hidden rounded-full bg-cyan-400/15">
                    {conv.contact_avatar_url ? (
                      <SafeImage
                        src={conv.contact_avatar_url.startsWith('/') ? `${process.env.NEXT_PUBLIC_API_URL}${conv.contact_avatar_url}` : conv.contact_avatar_url}
                        alt=""
                        className="w-full h-full object-cover"
                        fallback={<span className="text-sm font-medium text-cyan-200">{conv.contact_name?.charAt(0)?.toUpperCase() || '?'}</span>}
                      />
                    ) : (
                      <span className="text-primary-700 font-medium text-sm">
                        {conv.contact_name?.charAt(0)?.toUpperCase() || '?'}
                      </span>
                    )}
                  </div>
                  <div className="flex-1 min-w-0">
                    <div className="flex items-center justify-between">
                      <span className="truncate text-sm font-medium text-slate-100">
                        {conv.contact_name || conv.contact_phone}
                      </span>
                      <span className="text-xs text-slate-500">{formatTime(conv.last_message_at)}</span>
                    </div>
                    <p className="mt-0.5 truncate text-xs text-slate-400">
                      {conv.last_message_preview || 'Sem mensagens'}
                    </p>
                    <div className="flex items-center gap-2 mt-1">
                      {conv.channel_name && <span className="text-xs text-slate-500">{conv.channel_name}</span>}
                      {conv.unread_count > 0 && (
                        <span className="inline-flex items-center justify-center w-5 h-5 bg-primary-600 text-white text-xs rounded-full">
                          {conv.unread_count}
                        </span>
                      )}
                    </div>
                  </div>
                </button>
              ))}
              {conversations.length === 0 && (
                <div className="p-8 text-center text-gray-400 text-sm">Nenhuma conversa encontrada</div>
              )}
              {hasMoreConversations && conversations.length > 0 && (
                <button
                  type="button"
                  onClick={() => fetchConversations(false, conversations.length)}
                  disabled={loadingMoreConversations}
                  className="w-full py-3 text-sm font-medium text-primary-600 hover:bg-gray-50 disabled:opacity-60"
                >
                  {loadingMoreConversations ? 'Carregando...' : 'Carregar mais conversas'}
                </button>
              )}
            </>
          )}
        </div>
      </div>

      {/* Chat Area */}
      {selectedConv ? (
        <div
          className={clsx('chat-bg min-w-0 flex-1 flex flex-col bg-gray-50 relative', isDragging && 'ring-2 ring-primary-500 ring-inset')}
          onDragOver={handleDragOver}
          onDragLeave={handleDragLeave}
          onDrop={handleDrop}
          onPaste={handlePaste}
        >
          {showResolvedScreen && (
            <div className="chat-completion absolute inset-0 z-20 flex items-center justify-center bg-[#050b16]/95 p-6 backdrop-blur-sm">
              <div className="chat-completion-card w-full max-w-md rounded-3xl border border-cyan-400/20 bg-gradient-to-br from-[#112238] to-[#0c1929] p-8 text-center shadow-2xl">
                <div className="mx-auto mb-5 flex h-16 w-16 items-center justify-center rounded-full bg-emerald-400/15 text-4xl">✓</div>
                <h2 className="text-2xl font-bold text-gray-900 dark:text-white">Atendimento concluído</h2>
                <p className="mt-2 text-sm leading-6 text-slate-400">Boa! O chamado de <strong className="text-slate-200">{selectedConv.contact_name || selectedConv.contact_phone}</strong> foi encerrado com sucesso.</p>
                <p className="mt-1 text-xs text-slate-500">Você pode voltar para a fila ou reabrir se precisar continuar.</p>
                <div className="mt-7 flex flex-col gap-2 sm:flex-row sm:justify-center">
                  <button type="button" onClick={() => setSelectedConv(null)} className="rounded-xl bg-cyan-400 px-4 py-2.5 text-sm font-semibold text-slate-950 transition hover:bg-cyan-300">Voltar para conversas</button>
                  <button type="button" onClick={reopenConversation} className="rounded-xl border border-slate-600 px-4 py-2.5 text-sm font-semibold text-slate-200 transition hover:border-cyan-400 hover:text-cyan-200">Reabrir atendimento</button>
                </div>
              </div>
            </div>
          )}
          {/* Drag overlay */}
          {isDragging && (
            <div className="absolute inset-0 bg-primary-500/10 z-10 flex items-center justify-center pointer-events-none">
              <div className="bg-white rounded-xl shadow-lg p-6 text-center">
                <Paperclip size={32} className="text-primary-600 mx-auto mb-2" />
                <p className="text-gray-700 font-medium">Solte o arquivo aqui</p>
              </div>
            </div>
          )}
          {/* Chat Header */}
          <div className="flex flex-col gap-3 border-b border-slate-800 bg-white/95 dark:bg-[#081525]/95 px-3 py-3 backdrop-blur sm:px-6 sm:py-4 lg:flex-row lg:items-center lg:justify-between">
            <div className="flex min-w-0 items-center gap-3">
              <button
                type="button"
                onClick={() => setSelectedConv(null)}
                className="rounded-lg p-2 text-gray-500 hover:bg-gray-100 md:hidden"
                aria-label="Voltar para lista"
              >
                <ArrowLeft size={18} />
              </button>
              <button
                type="button"
                onClick={() => selectedConv.contact_avatar_url && setAvatarPreview({ url: resolveAvatar(selectedConv.contact_avatar_url), name: selectedConv.contact_name })}
                className={clsx(
                  'w-10 h-10 bg-primary-100 rounded-full flex items-center justify-center overflow-hidden shrink-0',
                  selectedConv.contact_avatar_url && 'cursor-zoom-in transition-opacity hover:opacity-80'
                )}
                aria-label={selectedConv.contact_avatar_url ? 'Ampliar foto do contato' : undefined}
              >
                {selectedConv.contact_avatar_url ? (
                  <SafeImage
                    src={selectedConv.contact_avatar_url.startsWith('/') ? `${process.env.NEXT_PUBLIC_API_URL}${selectedConv.contact_avatar_url}` : selectedConv.contact_avatar_url}
                    alt="" className="w-full h-full object-cover"
                    fallback={<span className="font-medium text-primary-700">{selectedConv.contact_name?.charAt(0)?.toUpperCase() || '?'}</span>}
                  />
                ) : (
                  <span className="text-primary-700 font-medium">
                    {selectedConv.contact_name?.charAt(0)?.toUpperCase() || '?'}
                  </span>
                )}
              </button>
              <div className="min-w-0">
                <h3 className="truncate font-medium text-gray-900">
                  {selectedConv.contact_name || selectedConv.contact_phone}
                </h3>
                <p className="truncate text-xs text-gray-500">{selectedConv.contact_phone}</p>
                {selectedConv.customer_company_name && (
                  <p className="mt-0.5 flex items-center gap-1 truncate text-xs text-primary-600 dark:text-primary-300">
                    <Building2 size={12} />
                    {selectedConv.customer_company_name}
                  </p>
                )}
              </div>
            </div>

            <div className="flex w-full flex-wrap items-center gap-2 lg:w-auto">
              <select
                value={selectedConv.customer_company_id || ''}
                onChange={(e) => linkCompanyToConversation(e.target.value)}
                className="w-full min-w-0 rounded-lg border border-gray-200 bg-white px-3 py-2 text-xs text-gray-700 focus:border-primary-500 focus:outline-none sm:w-auto sm:min-w-[210px] dark:border-gray-700 dark:bg-gray-800 dark:text-gray-100"
                title="Vincular empresa"
              >
                <option value="">Sem empresa vinculada</option>
                {companies.map((company) => (
                  <option key={company.id} value={company.id}>{company.name}</option>
                ))}
              </select>
              {/* Open Chat / Assign to me */}
              {!selectedConv.assigned_to && (
                <button
                  onClick={assignToMe}
                  className="px-3 py-1.5 bg-primary-600 text-white text-xs font-medium rounded-lg hover:bg-primary-700 flex items-center gap-1"
                  title="Abrir chat e atribuir a mim"
                >
                  <MessageSquare size={14} />
                  Abrir Chat
                </button>
              )}
              {/* Assign to me (if already assigned to someone else) */}
              {selectedConv.assigned_to && selectedConv.assigned_to !== user?.id && (
                <button
                  onClick={assignToMe}
                  className="p-2 text-gray-400 hover:text-primary-600 hover:bg-primary-50 rounded-lg"
                  title="Atribuir a mim"
                >
                  <UserPlus size={18} />
                </button>
              )}
              {/* Transfer */}
              <button
                onClick={() => setShowTransferModal(true)}
                className="p-2 text-gray-400 hover:text-orange-600 hover:bg-orange-50 rounded-lg"
                title="Transferir conversa"
              >
                <ArrowRightLeft size={18} />
              </button>
              {/* Mention */}
              <button
                onClick={() => setShowMentionModal(true)}
                className="p-2 text-gray-400 hover:text-purple-600 hover:bg-purple-50 rounded-lg"
                title="Mencionar colega em nota interna"
              >
                <AtSign size={18} />
              </button>
              {/* Resolve */}
              {selectedConv.status !== 'resolved' && (
                <button
                  onClick={resolveConversation}
                  className="px-3 py-1.5 bg-green-600 text-white text-xs font-medium rounded-lg hover:bg-green-700 flex items-center gap-1"
                  title="Resolver conversa"
                >
                  <CheckCircle size={14} />
                  Resolver
                </button>
              )}
              {/* Reopen */}
              {selectedConv.status === 'resolved' && (
                <button
                  onClick={reopenConversation}
                  className="px-3 py-1.5 bg-yellow-600 text-white text-xs font-medium rounded-lg hover:bg-yellow-700 flex items-center gap-1"
                  title="Reabrir conversa"
                >
                  <RotateCcw size={14} />
                  Reabrir
                </button>
              )}
              {/* More */}
              <div className="relative">
                {!isWideScreen && (
                  <button type="button" onClick={() => setShowContactPanel((open) => !open)} className="p-2 text-gray-400 hover:text-gray-600 hover:bg-gray-100 rounded-lg" aria-label="Dados do contato">
                    <UserRound size={18} />
                  </button>
                )}
                <button type="button" onClick={() => setShowConversationMenu((open) => !open)} className="p-2 text-gray-400 hover:text-gray-600 hover:bg-gray-100 rounded-lg" aria-label="Mais opções">
                  <MoreVertical size={18} />
                </button>
                {showConversationMenu && (
                  <div className="absolute right-0 top-full z-30 mt-2 w-64 rounded-lg border border-gray-200 bg-white p-1 shadow-lg dark:border-gray-700 dark:bg-gray-900">
                    {selectedConv?.glpi_cnpj && (
                      <button type="button" onClick={unlinkGlpiCnpj} className="flex w-full items-center gap-2 rounded-md px-3 py-2 text-left text-sm text-gray-700 hover:bg-gray-50 dark:text-gray-200 dark:hover:bg-gray-800">
                        <Unlink size={16} /> Desvincular CNPJ ({selectedConv.glpi_cnpj})
                      </button>
                    )}
                    <button type="button" onClick={blockSelectedContact} className="flex w-full items-center gap-2 rounded-md px-3 py-2 text-left text-sm text-red-600 hover:bg-red-50 dark:hover:bg-red-950/40">
                      <Ban size={16} /> Bloquear contato
                    </button>
                  </div>
                )}
              </div>
            </div>
          </div>

          <ConversationSLABar conversation={selectedConv} />

          {/* Messages */}
          <div className="min-h-0 flex-1 overflow-y-auto px-3 py-4 space-y-3 sm:px-6">
            {messagesLoading ? (
              <LoadingState label="Carregando conversa..." />
            ) : (
              <>
            {hasMoreMessages && (
              <div className="text-center py-2">
                <button onClick={loadOlderMessages} disabled={loadingMore} className="text-xs text-primary-600 hover:text-primary-700 font-medium px-3 py-1.5 rounded-lg hover:bg-primary-50 transition-colors">
                  {loadingMore ? 'Carregando...' : '↑ Carregar mensagens anteriores'}
                </button>
              </div>
            )}
            {messages.map((msg) => (
              <div
                key={msg.id}
                className={clsx(
                  'message-enter flex items-end gap-2',
                  msg.sender_type === 'user' ? 'justify-end' : 'justify-start'
                )}
                onContextMenu={(e) => handleMessageContextMenu(e, msg)}
                {...longPressHandlers((x, y) => {
                  setConversationContextMenu(null)
                  setContextMenu({ ...clampMenuPosition(x, y), message: msg })
                })}
              >
                {msg.sender_type !== 'user' && (
                  <div className="h-8 w-8 shrink-0 overflow-hidden rounded-full bg-gray-200">
                    {msg.sender_avatar_url || selectedConv?.contact_avatar_url ? (
                      <SafeImage
                        src={resolveAvatar(msg.sender_avatar_url || selectedConv?.contact_avatar_url)}
                        alt={msg.sender_name || selectedConv?.contact_name || 'Contato'}
                        className="h-full w-full object-cover"
                        fallback={<div className="flex h-full w-full items-center justify-center text-xs font-semibold text-gray-600">{(msg.sender_name || selectedConv?.contact_name || 'C').charAt(0).toUpperCase()}</div>}
                      />
                    ) : (
                      <div className="flex h-full w-full items-center justify-center text-xs font-semibold text-gray-600">
                        {(msg.sender_name || selectedConv?.contact_name || 'C').charAt(0).toUpperCase()}
                      </div>
                    )}
                  </div>
                )}
                <div
                  className={clsx(
                    'max-w-[85%] rounded-2xl px-4 py-2.5 shadow-sm sm:max-w-[70%]',
                    msg.is_private
                      ? 'border border-yellow-300 bg-yellow-50 text-yellow-900'
                      : msg.sender_type === 'user'
                        ? 'bg-gradient-to-br from-blue-600 to-cyan-500 text-white rounded-br-md shadow-lg shadow-blue-950/20'
                        : 'bg-white dark:bg-[#112238] text-slate-100 rounded-bl-md border border-slate-700/80'
                  )}
                >
                  {/* Sender name */}
                  {msg.sender_type === 'user' && msg.sender_name && (
                    <p className={`text-xs font-bold mb-0.5 ${msg.is_private ? 'text-yellow-900' : 'text-white/90'}`}>
                      {msg.sender_name}
                    </p>
                  )}
                  {msg.sender_type === 'bot' && (
                    <p className="text-xs font-bold mb-0.5 text-purple-600">
                      🤖 {msg.sender_name || 'Bot'}
                    </p>
                  )}

                  {msg.is_private && (
                    <p className="text-xs font-medium text-yellow-600 mb-1">🔒 Nota interna</p>
                  )}

                  {/* Reply quote */}
                  {msg.reply_to_content && (
                    <div className={`mb-2 p-2 rounded-lg border-l-3 ${
                      msg.sender_type === 'user'
                        ? 'bg-white/10 border-l-white/50'
                        : 'bg-gray-100 border-l-primary-400'
                    }`}>
                      <p className={`text-xs font-medium ${msg.sender_type === 'user' ? 'text-white/80' : 'text-primary-600'}`}>
                        {msg.reply_to_sender || 'Contato'}
                      </p>
                      <p className={`text-xs truncate ${msg.sender_type === 'user' ? 'text-white/60' : 'text-gray-500'}`}>
                        {stripWhatsAppMarkup(msg.reply_to_content)}
                      </p>
                    </div>
                  )}

                  {(msg.message_type === 'image' || msg.message_type === 'gif' || msg.message_type === 'sticker') && msg.media_url && (
                    <div className="mb-2">
                      {msg.media_url === 'sent' ? (
                        <div className="flex items-center gap-2 text-xs opacity-70">
                          <Camera size={16} /> {msg.message_type === 'gif' ? 'GIF enviado' : msg.message_type === 'sticker' ? 'Figurinha enviada' : 'Imagem enviada'}
                        </div>
                      ) : (
                        <SafeImage
                          src={msg.media_url.startsWith('data:') ? msg.media_url : `${process.env.NEXT_PUBLIC_API_URL}${msg.media_url}`}
                          alt={msg.message_type === 'gif' ? 'GIF' : msg.message_type === 'sticker' ? 'Figurinha' : 'Imagem'}
                          className="max-w-full rounded-lg max-h-60 object-cover cursor-pointer"
                          onError={() => { retryMediaWithFreshUrl(msg) }}
                          onClick={() => openMedia(msg)}
                          fallback={<div className="flex min-h-24 items-center justify-center gap-2 rounded-lg bg-gray-100 px-4 text-xs text-gray-500"><ImageOff size={18} /> Imagem indisponível</div>}
                        />
                      )}
                    </div>
                  )}

                  {msg.message_type === 'audio' && msg.media_url && (
                    <div className="mb-1">
                      {msg.media_url === 'sent' ? (
                        <div className="flex items-center gap-2 text-xs opacity-70">
                          <Mic size={16} /> Áudio enviado ✓
                        </div>
                      ) : failedMediaIds[msg.id] ? (
                        <div className="flex items-center gap-2 rounded-lg bg-gray-100 px-3 py-2 text-xs text-gray-500">
                          <MicOff size={16} /> Áudio indisponível
                        </div>
                      ) : (
                        <AudioMessagePlayer
                          id={msg.id}
                          src={msg.media_url.startsWith('data:') ? msg.media_url : `${process.env.NEXT_PUBLIC_API_URL}${msg.media_url}`}
                          isOwn={msg.sender_type === 'user'}
                          onError={() => {
                            if (!retryMediaWithFreshUrl(msg)) setFailedMediaIds((current) => ({ ...current, [msg.id]: true }))
                          }}
                        />
                      )}
                    </div>
                  )}

                  {msg.message_type === 'video' && msg.media_url && (
                    <div className="mb-2">
                      {failedMediaIds[msg.id] ? (
                        <div className="flex min-h-24 items-center justify-center gap-2 rounded-lg bg-gray-100 px-4 text-xs text-gray-500"><Video size={18} /> Vídeo indisponível</div>
                      ) : (
                        <video key={msg.media_url} controls className="max-w-full rounded-lg max-h-60" onError={() => {
                          if (!retryMediaWithFreshUrl(msg)) setFailedMediaIds((current) => ({ ...current, [msg.id]: true }))
                        }}>
                          <source src={msg.media_url.startsWith('data:') ? msg.media_url : `${process.env.NEXT_PUBLIC_API_URL}${msg.media_url}`} />
                        </video>
                      )}
                    </div>
                  )}

                  {msg.message_type === 'document' && (
                    <div className="mb-1 flex min-w-0 items-center gap-2 rounded-lg bg-gray-50 p-2">
                      <FileText size={20} className="shrink-0 text-gray-500" />
                      <button
                        type="button"
                        onClick={() => void openMedia(msg)}
                        className="min-w-0 flex-1 truncate text-left text-sm text-primary-600 underline"
                        title={msg.media_filename || msg.content || 'Documento'}
                      >
                        {msg.media_filename || msg.content || 'Documento'}
                      </button>
                      <button
                        type="button"
                        onClick={() => void downloadMedia(msg)}
                        className="rounded p-1 text-gray-500 hover:bg-gray-200 hover:text-primary-600"
                        title="Baixar documento"
                        aria-label={`Baixar ${msg.media_filename || msg.content || 'documento'}`}
                      >
                        <Download size={18} />
                      </button>
                    </div>
                  )}

				  {msg.content && msg.message_type !== 'audio' && (msg.message_type !== 'document' || (!!msg.media_filename && msg.content !== msg.media_filename)) && (
                    <p className="text-sm whitespace-pre-wrap break-words">
                      <MessageText content={msg.content} isOwn={msg.sender_type === 'user'} />
                    </p>
                  )}

                  <div className={clsx(
                    'flex items-center justify-end gap-1 mt-1',
                    msg.sender_type === 'user' ? 'text-white/70' : 'text-gray-400'
                  )}>
                    <span className="text-xs">{formatTime(msg.created_at)}</span>
                    {msg.sender_type === 'user' && getStatusIcon(msg.status)}
                  </div>
                </div>
                {msg.sender_type === 'user' && (
                  <div className="h-8 w-8 shrink-0 overflow-hidden rounded-full bg-primary-100">
                    {msg.sender_avatar_url || user?.avatar_url ? (
                      <SafeImage
                        src={resolveAvatar(msg.sender_avatar_url || user?.avatar_url)}
                        alt={msg.sender_name || user?.name || 'Usuário'}
                        className="h-full w-full object-cover"
                        fallback={<div className="flex h-full w-full items-center justify-center text-xs font-semibold text-primary-700">{(msg.sender_name || user?.name || 'U').charAt(0).toUpperCase()}</div>}
                      />
                    ) : (
                      <div className="flex h-full w-full items-center justify-center text-xs font-semibold text-primary-700">
                        {(msg.sender_name || user?.name || 'U').charAt(0).toUpperCase()}
                      </div>
                    )}
                  </div>
                )}
              </div>
            ))}
            <div ref={messagesEndRef} />
            {/* Typing indicator — live, shows who exactly is typing/recording */}
            {contactTyping && (
              <div className="flex justify-start message-enter">
                <div className="flex items-center gap-2 rounded-2xl rounded-bl-md border border-gray-100 bg-white px-4 py-2.5 shadow-sm dark:border-gray-800 dark:bg-gray-900">
                  {!contactRecording && (
                    <span className="flex items-center gap-1">
                      <span className="h-1.5 w-1.5 animate-bounce rounded-full bg-gray-400 [animation-delay:-0.3s]" />
                      <span className="h-1.5 w-1.5 animate-bounce rounded-full bg-gray-400 [animation-delay:-0.15s]" />
                      <span className="h-1.5 w-1.5 animate-bounce rounded-full bg-gray-400" />
                    </span>
                  )}
                  <p className="text-xs text-gray-500 italic dark:text-gray-400">
                    {contactRecording
                      ? `🎙️ ${selectedConv?.contact_name || 'Contato'} está gravando áudio...`
                      : `✍️ ${selectedConv?.contact_name || 'Contato'} está digitando...`}
                  </p>
                </div>
              </div>
            )}
              </>
            )}
          </div>

          {/* Message Input */}
          <div className="border-t border-slate-800 bg-white/95 dark:bg-[#081525]/95 backdrop-blur">
            {/* Reply bar */}
            {replyingTo && (
              <div className="px-4 pt-3 flex items-center gap-3 border-b border-gray-100 pb-2">
                <div className="flex-1 bg-gray-50 rounded-lg p-2 border-l-4 border-primary-500">
                  <p className="text-xs font-medium text-primary-600">
                    {replyingTo.sender_type === 'user' ? 'Você' : replyingTo.sender_name || 'Contato'}
                  </p>
                  <p className="text-xs text-gray-500 truncate">{replyingTo.content || '📎 Mídia'}</p>
                </div>
                <button onClick={() => setReplyingTo(null)} aria-label="Cancelar resposta" className="text-gray-400 hover:text-gray-600">
                  <X size={16} />
                </button>
              </div>
            )}
            <div className="p-3 sm:p-4">
            {noteMode && !isRecording && (
              <div className="mb-2 flex items-center justify-between gap-3 rounded-lg border border-yellow-300 bg-yellow-50 px-3 py-2 text-xs font-medium text-yellow-900">
                <span>🔒 Nota interna: só a equipe vê. O cliente não recebe.</span>
                <button type="button" onClick={() => setNoteMode(false)} className="shrink-0 underline">Escrever ao cliente</button>
              </div>
            )}
            {isRecording ? (
              <div className="flex items-center gap-3 sm:gap-4">
                <button onClick={cancelRecording} aria-label="Cancelar gravação" className="shrink-0 p-2 text-red-500 hover:bg-red-50 dark:hover:bg-red-500/10 rounded-lg">
                  <X size={20} />
                </button>
                <div className="w-2.5 h-2.5 shrink-0 rounded-full bg-red-500 animate-pulse" />
                <span className="shrink-0 text-sm font-mono text-gray-600 dark:text-gray-300 tabular-nums">
                  {formatRecordingTime(recordingTime)}
                </span>
                <div className="flex h-8 flex-1 items-center gap-[2px] overflow-hidden">
                  {Array.from({ length: RECORDING_WAVEFORM_BARS }, (_, i) => {
                    const level = recordingLevels[recordingLevels.length - RECORDING_WAVEFORM_BARS + i]
                    return (
                      <span
                        key={i}
                        className={clsx(
                          'w-[3px] shrink-0 rounded-full transition-[height] duration-75',
                          level === undefined ? 'bg-gray-200 dark:bg-gray-700' : 'bg-red-500'
                        )}
                        style={{ height: `${Math.max(10, (level ?? 0.06) * 100)}%` }}
                      />
                    )
                  })}
                </div>
                <button
                  onClick={stopRecording}
                  className="shrink-0 p-3 bg-primary-600 text-white rounded-xl hover:bg-primary-700"
                >
                  <Send size={18} />
                </button>
              </div>
            ) : (
              <form onSubmit={sendMessage} className="flex items-end gap-2 sm:gap-3">
                {/* Attach: e-mail conversations only send text */}
                {selectedConv.channel_type !== 'email' && <div className="relative">
                  <button
                    type="button"
                    onClick={() => setShowAttachMenu(!showAttachMenu)}
                    className="p-2 text-gray-400 hover:text-gray-600 rounded-lg hover:bg-gray-100"
                  >
                    <Paperclip size={20} />
                  </button>

                  {showAttachMenu && (
                    <div className="absolute bottom-12 left-0 bg-white rounded-xl shadow-lg border border-gray-200 p-2 w-48 z-10">
                      <label className="flex items-center gap-3 px-3 py-2 hover:bg-gray-50 rounded-lg cursor-pointer text-sm text-gray-700">
                        <Camera size={16} className="text-blue-500" />
                        Foto
                        <input type="file" accept="image/*" className="hidden" onChange={(e) => handleFileUpload(e, 'image')} ref={fileInputRef} />
                      </label>
                      <label className="flex items-center gap-3 px-3 py-2 hover:bg-gray-50 rounded-lg cursor-pointer text-sm text-gray-700">
                        <Video size={16} className="text-purple-500" />
                        Vídeo
                        <input type="file" accept="video/*" className="hidden" onChange={(e) => handleFileUpload(e, 'video')} />
                      </label>
                      <label className="flex items-center gap-3 px-3 py-2 hover:bg-gray-50 rounded-lg cursor-pointer text-sm text-gray-700">
                        <File size={16} className="text-orange-500" />
                        Documento
                        <input type="file" accept=".pdf,.doc,.docx,.xls,.xlsx,.txt,.zip" className="hidden" onChange={(e) => handleFileUpload(e, 'document')} />
                      </label>
                    </div>
                  )}
                </div>}

                {/* Internal note */}
                <button
                  type="button"
                  onClick={() => { setNoteMode(!noteMode); setReplyingTo(null); composerRef.current?.focus() }}
                  aria-pressed={noteMode}
                  title={noteMode ? 'Voltar a escrever ao cliente' : 'Escrever nota interna (só a equipe vê)'}
                  className={clsx('rounded-lg p-2', noteMode ? 'bg-yellow-100 text-yellow-700' : 'text-gray-400 hover:bg-gray-100 hover:text-gray-600')}
                >
                  <StickyNote size={20} />
                </button>

                {/* Input */}
                <div className="flex-1 relative">
                  <textarea
                    ref={composerRef}
                    rows={1}
                    value={newMessage}
                    aria-label="Mensagem"
                    onChange={(e) => {
                      const val = e.target.value
                      setNewMessage(val)
                      // Grow with the text (up to the max-h-32 cap) so a long
                      // or multi-line message is actually visible.
                      e.target.style.height = 'auto'
                      e.target.style.height = `${e.target.scrollHeight}px`
                      // Quick reply trigger
                      if (val.startsWith('/')) {
                        setShowQuickReplies(true)
                        setQuickReplyFilter(val.slice(1).toLowerCase())
                        setSelectedQuickReplyIndex(0)
                      } else {
                        setShowQuickReplies(false)
                      }
                    }}
                    onKeyDown={(e) => {
                      if (showQuickReplies) {
                        const filtered = quickReplies.filter(
                          (r) =>
                            r.shortcut.toLowerCase().includes(quickReplyFilter) ||
                            r.content.toLowerCase().includes(quickReplyFilter) ||
                            (r.title && r.title.toLowerCase().includes(quickReplyFilter))
                        )
                        if (e.key === 'ArrowDown') {
                          e.preventDefault()
                          setSelectedQuickReplyIndex((prev) => Math.min(prev + 1, filtered.length - 1))
                        } else if (e.key === 'ArrowUp') {
                          e.preventDefault()
                          setSelectedQuickReplyIndex((prev) => Math.max(prev - 1, 0))
                        } else if (e.key === 'Enter' && !e.shiftKey && filtered.length > 0) {
                          e.preventDefault()
                          // filtered can shrink (e.g. quick replies refetched) after the
                          // index was set, so clamp instead of trusting the stale index.
                          const reply = filtered[Math.min(selectedQuickReplyIndex, filtered.length - 1)]
                          if (reply) {
                            setNewMessage(reply.content)
                            setShowQuickReplies(false)
                          }
                        } else if (e.key === 'Escape') {
                          setShowQuickReplies(false)
                        } else if (e.key === 'Enter' && !e.shiftKey && !isTouchDevice()) {
                          // A "/..." message that matches no shortcut is just
                          // a message; Enter did nothing here before.
                          e.preventDefault()
                          setShowQuickReplies(false)
                          sendMessage()
                        }
                      } else if (e.key === 'Enter' && !e.shiftKey && !isTouchDevice()) {
                        // On touch keyboards Enter inserts a newline (there is
                        // no Shift), and the send button sends.
                        e.preventDefault()
                        sendMessage()
                      }
                    }}
                    placeholder={noteMode ? 'Escreva uma nota para a equipe...' : 'Digite uma mensagem... (/ para atalhos)'}
                    spellCheck={user?.spellcheck_enabled !== false}
                    lang="pt-BR"
                    className="min-h-[46px] w-full resize-none rounded-xl border border-slate-700 bg-slate-50 dark:bg-slate-900/80 px-4 py-3 pr-10 text-sm text-slate-100 outline-none placeholder:text-slate-500 focus:border-cyan-400 focus:ring-1 focus:ring-cyan-400/20 max-h-32"
                  />

                  {/* Quick Replies Dropdown */}
                  {showQuickReplies && (() => {
                    const filtered = quickReplies.filter(
                      (r) =>
                        r.shortcut.toLowerCase().includes(quickReplyFilter) ||
                        r.content.toLowerCase().includes(quickReplyFilter) ||
                        (r.title && r.title.toLowerCase().includes(quickReplyFilter))
                    )
                    if (filtered.length === 0) return null
                    return (
                      <div className="absolute bottom-14 left-0 w-full bg-white rounded-xl shadow-xl border border-gray-200 max-h-60 overflow-y-auto z-50">
                        <div className="p-2 border-b border-gray-100">
                          <span className="text-xs text-gray-400 font-medium px-2">Respostas Rápidas</span>
                        </div>
                        {filtered.map((reply, idx) => (
                          <button
                            key={reply.id}
                            type="button"
                            onClick={() => {
                              setNewMessage(reply.content)
                              setShowQuickReplies(false)
                            }}
                            className={clsx(
                              'w-full text-left px-3 py-2 hover:bg-gray-50 transition-colors flex items-start gap-3',
                              idx === selectedQuickReplyIndex && 'bg-primary-50'
                            )}
                          >
                            <code className="text-xs bg-gray-100 text-primary-600 px-1.5 py-0.5 rounded font-mono shrink-0 mt-0.5">
                              {reply.shortcut}
                            </code>
                            <div className="flex-1 min-w-0">
                              {reply.title && (
                                <p className="text-sm font-medium text-gray-700 truncate">{reply.title}</p>
                              )}
                              <p className="text-xs text-gray-500 truncate">{reply.content}</p>
                            </div>
                          </button>
                        ))}
                      </div>
                    )
                  })()}
                  <button
                    type="button"
                    onClick={() => setShowEmojiPicker(!showEmojiPicker)}
                    className="absolute right-3 top-1/2 -translate-y-1/2 text-gray-400 hover:text-yellow-500"
                  >
                    <Smile size={20} />
                  </button>

                  {/* Emoji Picker */}
                  {showEmojiPicker && (
                    <div className="absolute bottom-14 right-0 z-50">
                      <div className="bg-white rounded-xl shadow-xl border border-gray-200 p-3 w-80 max-h-72 overflow-y-auto">
                        <div className="grid grid-cols-8 gap-1">
                          {['😀','😂','🥹','😍','🥰','😘','😜','🤪','😎','🤩','🥳','😇','🙃','🤔','🫡','🤫','🫣','😬','😅','😢','😭','😤','🤬','🥺','😱','🫠','🤗','🤭','👍','👎','👋','🤝','🙏','💪','❤️','🔥','✨','💯','🎉','🎊','👏','🙌','💐','🌹','🌟','⭐','🌈','☀️','🌙','💬','📩','📎','📋','✅','❌','⚠️','💡','🔔','🕐','📅','💰','🏆','🎯','🚀','💻','📱','🎵','📸','🎬','📊','📈','🏢','👤','👥','🤖','💼','📞','✉️','🔗','🔒','🛒'].map((emoji) => (
                            <button
                              key={emoji}
                              type="button"
                              onClick={() => {
                                setNewMessage((prev) => prev + emoji)
                                setShowEmojiPicker(false)
                              }}
                              className="p-1.5 text-xl hover:bg-gray-100 rounded-lg transition-colors"
                            >
                              {emoji}
                            </button>
                          ))}
                        </div>
                      </div>
                    </div>
                  )}
                </div>

                {/* Mic */}
                {selectedConv.channel_type !== 'email' && <button
                  type="button"
                  onClick={startRecording}
                  className="p-2 text-gray-400 hover:text-red-500 rounded-lg hover:bg-red-50"
                  title="Gravar áudio"
                >
                  <Mic size={20} />
                </button>}

                {/* Send */}
                <button
                  type="submit"
                  disabled={!newMessage.trim()}
                  className="p-3 bg-primary-600 text-white rounded-xl hover:bg-primary-700 transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
                >
                  <Send size={18} />
                </button>
              </form>
            )}
            </div>
          </div>
        </div>
      ) : (
        <div className="hidden flex-1 items-center justify-center bg-gray-50 md:flex">
          <div className="text-center">
            <div className="w-16 h-16 bg-gray-100 rounded-full flex items-center justify-center mx-auto mb-4">
              <MessageSquare size={28} className="text-gray-400" />
            </div>
            <p className="text-gray-500 font-medium">Selecione uma conversa</p>
            <p className="text-gray-400 text-sm mt-1">Escolha uma conversa ao lado para começar</p>
          </div>
        </div>
      )}

      {/* Right Panel - Contact */}
      {selectedConv && (isWideScreen || showContactPanel) && (
        <ContactPanel
          drawer={!isWideScreen}
          onClose={() => setShowContactPanel(false)}
          conversation={selectedConv}
          users={users}
          teams={teams}
          onAssignUser={transferToUser}
          onAssignTeam={transferToTeam}
          onUnassign={unassignConversation}
          onUnassignTeam={unassignTeam}
          onSelectConversation={selectConversation}
          onAvatarClick={(url, name) => setAvatarPreview({ url, name })}
        />
      )}

      {/* Enlarged contact photo viewer */}
      {avatarPreview && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-4"
          onClick={() => setAvatarPreview(null)}
        >
          <button
            type="button"
            onClick={() => setAvatarPreview(null)}
            className="absolute right-4 top-4 rounded-full bg-white/10 p-2 text-white hover:bg-white/20"
            aria-label="Fechar"
          >
            <X size={22} />
          </button>
          <div className="flex max-h-full max-w-full flex-col items-center gap-3" onClick={(e) => e.stopPropagation()}>
            <SafeImage
              src={avatarPreview.url}
              alt={avatarPreview.name || 'Foto do contato'}
              className="max-h-[80vh] max-w-[90vw] rounded-lg object-contain shadow-2xl"
              fallback={<div className="flex h-60 w-60 items-center justify-center rounded-lg bg-gray-800 text-gray-400"><ImageOff size={40} /></div>}
            />
            {avatarPreview.name && <p className="text-sm font-medium text-white">{avatarPreview.name}</p>}
          </div>
        </div>
      )}

      {/* Transfer Modal */}
      {showTransferModal && (
        <div role="dialog" aria-modal="true" className="fixed inset-0 bg-black/50 flex items-center justify-center z-50 p-4">
          <div className="bg-white rounded-2xl p-6 w-full max-w-md max-h-[80vh] overflow-y-auto">
            <div className="flex items-center justify-between mb-4">
              <h3 className="text-lg font-semibold text-gray-900">Transferir conversa</h3>
              <button onClick={() => setShowTransferModal(false)} aria-label="Fechar" className="text-gray-400 hover:text-gray-600">
                <X size={20} />
              </button>
            </div>

            <h4 className="text-sm font-medium text-gray-500 mb-2">Para atendente:</h4>
            <div className="space-y-1 mb-4">
              {sortByPresence(users).map((u) => (
                <button
                  key={u.id}
                  onClick={() => requestTransferToUser(u)}
                  className="w-full flex items-center gap-3 p-3 hover:bg-gray-50 rounded-lg text-left"
                >
                  <div className="w-8 h-8 bg-primary-100 rounded-full flex items-center justify-center">
                    <span className="text-primary-700 text-xs font-medium">{u.name.charAt(0)}</span>
                  </div>
                  <div>
                    <p className="text-sm font-medium text-gray-900">{u.name}</p>
                    <p className="text-xs text-gray-400">{u.role_name}</p>
                  </div>
                  <PresenceBadge user={u} />
                </button>
              ))}
            </div>

            <h4 className="text-sm font-medium text-gray-500 mb-2">Para time:</h4>
            <div className="space-y-1">
              {teams.map((t) => (
                <button
                  key={t.id}
                  onClick={() => transferToTeam(t.id)}
                  className="w-full flex items-center gap-3 p-3 hover:bg-gray-50 rounded-lg text-left"
                >
                  <div className="w-8 h-8 bg-orange-100 rounded-full flex items-center justify-center">
                    <ArrowRightLeft size={14} className="text-orange-600" />
                  </div>
                  <div>
                    <p className="text-sm font-medium text-gray-900">{t.name}</p>
                    <p className="text-xs text-gray-400">{t.member_count} membros</p>
                  </div>
                </button>
              ))}
            </div>
          </div>
        </div>
      )}

      {/* Mention Modal */}
      {showMentionModal && (
        <div role="dialog" aria-modal="true" className="fixed inset-0 bg-black/50 flex items-center justify-center z-50 p-4">
          <div className="bg-white rounded-2xl p-6 w-full max-w-sm">
            <div className="flex items-center justify-between mb-4">
              <h3 className="text-lg font-semibold text-gray-900">Mencionar atendente</h3>
              <button onClick={() => setShowMentionModal(false)} aria-label="Fechar" className="text-gray-400 hover:text-gray-600">
                <X size={20} />
              </button>
            </div>
            <div className="space-y-1">
              {sortByPresence(users).map((u) => (
                <button
                  key={u.id}
                  onClick={() => mentionUser(u.name)}
                  className="w-full flex items-center gap-3 p-3 hover:bg-gray-50 rounded-lg text-left"
                >
                  <AtSign size={16} className="text-purple-500" />
                  <span className="text-sm text-gray-900">{u.name}</span>
                  <PresenceBadge user={u} />
                </button>
              ))}
            </div>
          </div>
        </div>
      )}

      {/* Call Modal */}
      {showCallModal && (
        <div role="dialog" aria-modal="true" className="fixed inset-0 bg-black/50 flex items-center justify-center z-50 p-4">
          <div className="bg-white rounded-2xl p-6 w-full max-w-sm text-center">
            <div className="w-16 h-16 bg-green-100 rounded-full flex items-center justify-center mx-auto mb-4">
              <PhoneCall size={28} className="text-green-600" />
            </div>
            <h3 className="text-lg font-semibold text-gray-900 mb-2">Ligar para</h3>
            <p className="text-gray-500 mb-1">{selectedConv?.contact_name}</p>
            <p className="text-gray-400 text-sm mb-6">{selectedConv?.contact_phone}</p>
            <p className="text-xs text-gray-400 mb-4">
              O WhatsApp não suporta chamadas via API. A chamada será aberta no seu WhatsApp.
            </p>
            <div className="flex gap-3">
              <button
                onClick={() => setShowCallModal(false)}
                className="btn-secondary flex-1"
              >
                Cancelar
              </button>
              <button
                onClick={() => {
                  window.open(`https://wa.me/${selectedConv?.contact_phone}`, '_blank')
                  makeCall()
                }}
                className="btn-primary flex-1"
              >
                <Phone size={16} /> Abrir WhatsApp
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Context Menu (right click) */}
      {contextMenu && (
        <div
          className="fixed z-50"
          style={{ top: contextMenu.y, left: contextMenu.x }}
        >
          <div className="bg-white rounded-lg shadow-lg border border-gray-200 py-1 min-w-[160px]" onClick={closeContextMenu}>
            <button
              onClick={() => replyToMessage(contextMenu.message)}
              className="w-full text-left px-4 py-2 text-sm text-gray-700 hover:bg-gray-50 flex items-center gap-2"
            >
              ↩️ Responder
            </button>
            {contextMenu.message.sender_type === 'user' && (
              <button
                onClick={() => deleteMessage(contextMenu.message)}
                className="w-full text-left px-4 py-2 text-sm text-red-600 hover:bg-red-50 flex items-center gap-2"
              >
                🗑️ Apagar mensagem
              </button>
            )}
          </div>
          <div className="fixed inset-0 -z-10" onClick={closeContextMenu} />
        </div>
      )}

      {/* Conversation Context Menu (right click on chat) */}
      {conversationContextMenu && (
        <div
          className="fixed z-50"
          style={{ top: conversationContextMenu.y, left: conversationContextMenu.x }}
        >
          <div className="w-[min(250px,calc(100vw-2rem))] rounded-xl border border-gray-200 bg-white py-1 shadow-xl dark:border-gray-800 dark:bg-gray-900">
            <button
              onClick={() => archiveConversationFromMenu(conversationContextMenu.conversation)}
              className="flex w-full items-center gap-2 px-4 py-2.5 text-left text-sm text-red-600 hover:bg-red-50 dark:hover:bg-red-950/30"
            >
              <CheckCheck size={16} />
              Encerrar atendimento
            </button>
            <button
              onClick={() => markConversationUnreadFromMenu(conversationContextMenu.conversation)}
              className="flex w-full items-center gap-2 px-4 py-2.5 text-left text-sm text-gray-700 hover:bg-gray-50 dark:text-gray-200 dark:hover:bg-gray-800"
            >
              <MailOpen size={16} />
              Marcar como nao lida
            </button>

            <div className="group relative">
              <button className="flex w-full items-center gap-2 px-4 py-2.5 text-left text-sm text-gray-700 hover:bg-gray-50 dark:text-gray-200 dark:hover:bg-gray-800">
                <ArrowRightLeft size={16} />
                Transferir para atendente
                <ChevronRight size={15} className="ml-auto" />
              </button>
              <div className="invisible absolute right-0 top-full z-10 mt-1 max-h-72 w-[min(230px,calc(100vw-2rem))] overflow-y-auto rounded-xl border border-gray-200 bg-white py-1 opacity-0 shadow-xl transition group-hover:visible group-hover:opacity-100 md:left-full md:right-auto md:top-0 md:mt-0 dark:border-gray-800 dark:bg-gray-900">
                {users.map((u) => (
                  <button
                    key={u.id}
                    onClick={() => transferConversationFromMenuToUser(conversationContextMenu.conversation, u.id)}
                    className="flex w-full items-center gap-2 px-3 py-2 text-left text-sm text-gray-700 hover:bg-gray-50 dark:text-gray-200 dark:hover:bg-gray-800"
                  >
                    <span className="flex h-7 w-7 shrink-0 items-center justify-center rounded-full bg-primary-100 text-xs font-semibold text-primary-700">
                      {u.name.charAt(0)}
                    </span>
                    <span className="truncate">{u.name}</span>
                    {u.is_online && <span className="ml-auto h-2 w-2 rounded-full bg-green-500" />}
                  </button>
                ))}
                {users.length === 0 && <p className="px-3 py-2 text-xs text-gray-400">Nenhum atendente</p>}
              </div>
            </div>

            <div className="group relative">
              <button className="flex w-full items-center gap-2 px-4 py-2.5 text-left text-sm text-gray-700 hover:bg-gray-50 dark:text-gray-200 dark:hover:bg-gray-800">
                <UsersRound size={16} />
                Transferir para time
                <ChevronRight size={15} className="ml-auto" />
              </button>
              <div className="invisible absolute right-0 top-full z-10 mt-1 max-h-72 w-[min(230px,calc(100vw-2rem))] overflow-y-auto rounded-xl border border-gray-200 bg-white py-1 opacity-0 shadow-xl transition group-hover:visible group-hover:opacity-100 md:left-full md:right-auto md:top-0 md:mt-0 dark:border-gray-800 dark:bg-gray-900">
                {teams.map((t) => (
                  <button
                    key={t.id}
                    onClick={() => transferConversationFromMenuToTeam(conversationContextMenu.conversation, t.id)}
                    className="flex w-full items-center gap-2 px-3 py-2 text-left text-sm text-gray-700 hover:bg-gray-50 dark:text-gray-200 dark:hover:bg-gray-800"
                  >
                    <UsersRound size={15} className="text-orange-500" />
                    <span className="truncate">{t.name}</span>
                    <span className="ml-auto text-xs text-gray-400">{t.member_count}</span>
                  </button>
                ))}
                {teams.length === 0 && <p className="px-3 py-2 text-xs text-gray-400">Nenhum time</p>}
              </div>
            </div>
          </div>
          <div className="fixed inset-0 -z-10" onClick={closeContextMenu} />
        </div>
      )}

      {/* File Preview Modal */}
      {pendingFile && (
        <div role="dialog" aria-modal="true" aria-label="Enviar arquivo" className="fixed inset-0 bg-black/70 flex items-center justify-center z-50 p-4">
          <div className="bg-white rounded-2xl p-6 w-full max-w-lg">
            <div className="flex items-center justify-between mb-4">
              <h3 className="text-lg font-semibold text-gray-900">Enviar arquivo</h3>
              <button onClick={cancelPendingFile} aria-label="Fechar" className="text-gray-400 hover:text-gray-600">
                <X size={20} />
              </button>
            </div>

            {/* Preview */}
            <div className="mb-4 flex justify-center bg-gray-50 rounded-lg p-4 min-h-[200px] items-center">
              {pendingFile.type === 'image' && pendingFile.preview ? (
                <SafeImage src={pendingFile.preview} alt="Prévia da imagem" className="max-h-60 rounded-lg object-contain" fallback={<div className="text-center text-gray-500"><ImageOff size={40} className="mx-auto mb-2" /><p className="text-sm">Não foi possível gerar a prévia</p></div>} />
              ) : pendingFile.type === 'video' ? (
                <div className="text-center">
                  <Video size={48} className="text-purple-400 mx-auto mb-2" />
                  <p className="text-sm text-gray-600">{pendingFile.file.name}</p>
                  <p className="text-xs text-gray-400">{(pendingFile.file.size / 1024 / 1024).toFixed(2)} MB</p>
                </div>
              ) : (
                <div className="text-center">
                  <FileText size={48} className="text-orange-400 mx-auto mb-2" />
                  <p className="text-sm text-gray-600">{pendingFile.file.name}</p>
                  <p className="text-xs text-gray-400">{(pendingFile.file.size / 1024 / 1024).toFixed(2)} MB</p>
                </div>
              )}
            </div>

            {/* Caption */}
            <div className="mb-4">
              <input
                type="text"
                value={pendingCaption}
                onChange={(e) => setPendingCaption(e.target.value)}
                placeholder="Adicionar legenda (opcional)..."
                className="input"
                onKeyDown={(e) => { if (e.key === 'Enter') confirmSendFile() }}
                autoFocus
              />
            </div>

            <div className="flex gap-3">
              <button onClick={cancelPendingFile} disabled={sendingFile} className="btn-secondary flex-1 disabled:opacity-50">
                Cancelar
              </button>
              <button onClick={confirmSendFile} disabled={sendingFile} className="btn-primary flex-1 disabled:opacity-60">
                {sendingFile ? <Loader2 size={16} className="animate-spin" /> : <Send size={16} />}
                {sendingFile ? 'Enviando...' : 'Enviar'}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}


const AUDIO_WAVEFORM_BARS = 40
const AUDIO_SPEEDS = [1, 1.5, 2]
const RECORDING_WAVEFORM_BARS = 40

function formatAudioTime(seconds: number) {
  if (!isFinite(seconds) || seconds < 0) return '0:00'
  const m = Math.floor(seconds / 60)
  const s = Math.floor(seconds % 60)
  return `${m}:${s.toString().padStart(2, '0')}`
}

// Deterministic pseudo-random bar heights seeded by the message id, so the
// waveform stays stable across re-renders even before (or if) real decoded
// peaks are available.
function fallbackWaveform(seedKey: string) {
  let seed = 0
  for (let i = 0; i < seedKey.length; i++) seed = (seed * 31 + seedKey.charCodeAt(i)) >>> 0
  const bars: number[] = []
  for (let i = 0; i < AUDIO_WAVEFORM_BARS; i++) {
    seed = (seed * 1103515245 + 12345) >>> 0
    bars.push(0.25 + (seed / 0xffffffff) * 0.75)
  }
  return bars
}

function AudioMessagePlayer({ id, src, isOwn, onError }: { id: string; src: string; isOwn: boolean; onError: () => void }) {
  const audioRef = useRef<HTMLAudioElement>(null)
  const [isPlaying, setIsPlaying] = useState(false)
  const [duration, setDuration] = useState(0)
  const [currentTime, setCurrentTime] = useState(0)
  const [speed, setSpeed] = useState(1)
  const [decodedPeaks, setDecodedPeaks] = useState<number[] | null>(null)
  const fallbackBars = useMemo(() => fallbackWaveform(id), [id])
  const bars = decodedPeaks || fallbackBars

  // Decoding the waveform downloads the whole file again and builds an
  // AudioContext, so a chat with many voice notes did all of that at once on
  // open. Only players that have scrolled into view do it now.
  const [nearViewport, setNearViewport] = useState(false)
  useEffect(() => {
    const element = audioRef.current?.parentElement
    if (!element || typeof IntersectionObserver === 'undefined') {
      setNearViewport(true)
      return
    }
    const observer = new IntersectionObserver(
      ([entry]) => {
        if (entry.isIntersecting) {
          setNearViewport(true)
          observer.disconnect()
        }
      },
      { rootMargin: '300px' }
    )
    observer.observe(element)
    return () => observer.disconnect()
  }, [])

  useEffect(() => {
    if (!nearViewport) return
    let cancelled = false
    const AudioCtx = window.AudioContext || (window as any).webkitAudioContext
    if (!AudioCtx) return
    const ctx: AudioContext = new AudioCtx()
    fetch(src)
      .then((res) => res.arrayBuffer())
      .then((buf) => ctx.decodeAudioData(buf))
      .then((audioBuffer) => {
        if (cancelled) return
        const channel = audioBuffer.getChannelData(0)
        const blockSize = Math.max(1, Math.floor(channel.length / AUDIO_WAVEFORM_BARS))
        const values: number[] = []
        for (let i = 0; i < AUDIO_WAVEFORM_BARS; i++) {
          let sum = 0
          const start = i * blockSize
          for (let j = 0; j < blockSize; j++) sum += Math.abs(channel[start + j] || 0)
          values.push(sum / blockSize)
        }
        const max = Math.max(...values, 0.0001)
        if (!cancelled) setDecodedPeaks(values.map((v) => Math.max(0.15, v / max)))
        // Voice notes recorded via MediaRecorder have no duration in their
        // container header, so the <audio> element reports duration as
        // Infinity/NaN until "fixed" (see the effect below). decodeAudioData
        // reads the whole file and always knows the real duration, so use it
        // as an immediate, reliable source while that fix is pending.
        if (!cancelled && isFinite(audioBuffer.duration) && audioBuffer.duration > 0) {
          setDuration((prev) => (prev > 0 && isFinite(prev) ? prev : audioBuffer.duration))
        }
      })
      .catch(() => {
        // Keep the deterministic fallback waveform — playback still works
        // via the native <audio> element regardless of decode success.
      })
      .finally(() => {
        try { ctx.close() } catch {}
      })
    return () => { cancelled = true }
  }, [src, nearViewport])

  // Chrome (and some other browsers) report duration as Infinity/NaN for
  // MediaRecorder-produced audio (no duration in the streamed container),
  // which also breaks seeking via currentTime. The standard workaround is to
  // seek near the end once so the browser scans the file and corrects it.
  // This must run as a SINGLE idempotent process shared by mount and by
  // click-to-seek — running it twice independently races two "seek to 1e101,
  // then reset to 0" cycles against each other, and whichever finishes last
  // wins, silently snapping playback back to 0 (sounding like a restart)
  // even after the user had already clicked a specific point.
  const durationFixedRef = useRef(false)
  const durationFixPromiseRef = useRef<Promise<void> | null>(null)
  const ensureFiniteDuration = (): Promise<void> => {
    const audio = audioRef.current
    if (!audio) return Promise.resolve()
    if (durationFixedRef.current || (isFinite(audio.duration) && audio.duration > 0)) {
      durationFixedRef.current = true
      if (isFinite(audio.duration) && audio.duration > 0) setDuration(audio.duration)
      return Promise.resolve()
    }
    if (durationFixPromiseRef.current) return durationFixPromiseRef.current
    durationFixPromiseRef.current = new Promise<void>((resolve) => {
      const onTimeUpdate = () => {
        audio.currentTime = 0
        audio.removeEventListener('timeupdate', onTimeUpdate)
        durationFixedRef.current = true
        durationFixPromiseRef.current = null
        if (isFinite(audio.duration) && audio.duration > 0) setDuration(audio.duration)
        resolve()
      }
      audio.addEventListener('timeupdate', onTimeUpdate)
      audio.currentTime = 1e101
    })
    return durationFixPromiseRef.current
  }

  useEffect(() => {
    const audio = audioRef.current
    if (!audio) return
    const onLoadedMetadata = () => { ensureFiniteDuration() }
    audio.addEventListener('loadedmetadata', onLoadedMetadata)
    audio.load()
    return () => audio.removeEventListener('loadedmetadata', onLoadedMetadata)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [src])

  const togglePlay = () => {
    const audio = audioRef.current
    if (!audio) return
    if (isPlaying) audio.pause()
    else audio.play().catch(() => {})
  }

  const seekToRatio = async (ratio: number) => {
    const audio = audioRef.current
    if (!audio || !duration) return
    const clamped = Math.max(0, Math.min(1, ratio))
    const target = clamped * duration
    // Wait for the (possibly already in-flight) duration fix to finish
    // before applying the real seek, instead of racing a second attempt.
    await ensureFiniteDuration()
    audio.currentTime = target
    setCurrentTime(target)
    // Clicking a point on the waveform should start listening from there,
    // like WhatsApp — not just move the cursor while staying paused.
    if (audio.paused) audio.play().catch(() => {})
  }

  const cycleSpeed = () => {
    const next = AUDIO_SPEEDS[(AUDIO_SPEEDS.indexOf(speed) + 1) % AUDIO_SPEEDS.length]
    setSpeed(next)
    if (audioRef.current) audioRef.current.playbackRate = next
  }

  const progress = duration > 0 ? currentTime / duration : 0
  const playedBars = Math.round(progress * bars.length)
  const timeLabel = formatAudioTime(isPlaying || currentTime > 0 ? currentTime : duration)

  return (
    <div className="flex min-w-[220px] items-center gap-2">
      <audio
        ref={audioRef}
        src={src}
        preload="metadata"
        onError={onError}
        onPlay={() => setIsPlaying(true)}
        onPause={() => setIsPlaying(false)}
        onEnded={() => setIsPlaying(false)}
        // Duration is handled by the fixDuration effect above (native
        // loadedmetadata/durationchange fire unreliable/Infinity values for
        // recorded voice notes, so a naive handler here would race with it).
        onTimeUpdate={(e) => setCurrentTime(e.currentTarget.currentTime)}
        className="hidden"
      />
      <button
        type="button"
        onClick={togglePlay}
        className={clsx(
          'flex h-9 w-9 shrink-0 items-center justify-center rounded-full transition-colors',
          isOwn ? 'bg-white/20 text-white hover:bg-white/30' : 'bg-primary-600 text-white hover:bg-primary-700'
        )}
      >
        {isPlaying ? <Pause size={15} fill="currentColor" /> : <Play size={15} fill="currentColor" className="ml-0.5" />}
      </button>
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        <button
          type="button"
          onClick={(e) => {
            const rect = e.currentTarget.getBoundingClientRect()
            seekToRatio((e.clientX - rect.left) / rect.width)
          }}
          className="group relative flex h-8 w-full items-center gap-[2px]"
          aria-label="Clique para ouvir a partir deste ponto"
        >
          {bars.map((height, i) => (
            <span
              key={i}
              className={clsx(
                'w-[3px] shrink-0 rounded-full transition-colors',
                i < playedBars ? (isOwn ? 'bg-white' : 'bg-primary-600') : (isOwn ? 'bg-white/35' : 'bg-gray-300')
              )}
              style={{ height: `${Math.max(15, height * 100)}%` }}
            />
          ))}
          {/* Playhead: exact position, independent of the coarser per-bar fill above */}
          <span
            className={clsx(
              'pointer-events-none absolute top-1/2 h-3.5 w-[2px] -translate-y-1/2 rounded-full shadow-sm transition-opacity',
              isOwn ? 'bg-white' : 'bg-primary-700',
              duration > 0 ? 'opacity-100' : 'opacity-0'
            )}
            style={{ left: `${progress * 100}%` }}
          />
        </button>
        <div className="flex items-center justify-between">
          <span className={clsx('text-[10px] tabular-nums', isOwn ? 'text-white/70' : 'text-gray-400')}>{timeLabel}</span>
          <button
            type="button"
            onClick={cycleSpeed}
            className={clsx(
              'rounded px-1.5 py-0.5 text-[10px] font-medium transition-colors',
              isOwn ? 'bg-white/20 text-white hover:bg-white/30' : 'bg-gray-200 text-gray-600 hover:bg-gray-300'
            )}
          >
            {speed}x
          </button>
        </div>
      </div>
    </div>
  )
}

function ConversationSLABar({ conversation }: { conversation: Conversation }) {
  const [now, setNow] = useState(Date.now())

  useEffect(() => {
    const interval = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(interval)
  }, [])

  if (!conversation.customer_company_id || (!conversation.first_response_due_at && !conversation.resolution_due_at)) {
    return null
  }

  const renderItem = (label: string, dueAt?: string, doneAt?: string) => {
    if (!dueAt) return null
    const start = new Date(conversation.created_at).getTime()
    const due = new Date(dueAt).getTime()
    const done = doneAt ? new Date(doneAt).getTime() : null
    const end = done || now
    const total = Math.max(due - start, 1)
    const used = Math.max(end - start, 0)
    const percent = Math.min(Math.round((used / total) * 100), 100)
    const breached = !done && now > due
    const doneBreached = Boolean(done && done > due)
    const remainingMs = due - now
    const minutes = Math.abs(Math.ceil(remainingMs / 60000))
    const status = done
      ? doneBreached ? 'Concluído fora do SLA' : 'Concluído dentro do SLA'
      : breached ? `Estourou há ${minutes} min` : `${minutes} min restantes`

    return (
      <div className="min-w-[220px] flex-1">
        <div className="mb-1 flex items-center justify-between gap-3 text-xs">
          <span className="font-medium text-gray-700 dark:text-gray-200">{label}</span>
          <span className={breached || doneBreached ? 'text-red-600' : 'text-green-600'}>{status}</span>
        </div>
        <div className="h-2 overflow-hidden rounded-full bg-gray-200 dark:bg-gray-700">
          <div
            className={clsx('h-full rounded-full transition-all', breached || doneBreached ? 'bg-red-500' : 'bg-green-500')}
            style={{ width: `${percent}%` }}
          />
        </div>
      </div>
    )
  }

  return (
    <div className="border-b border-gray-200 bg-white px-6 py-3 dark:border-gray-800 dark:bg-gray-900">
      <div className="flex flex-wrap items-center gap-4">
        <div className="flex items-center gap-2 text-sm font-medium text-gray-700 dark:text-gray-200">
          <Timer size={16} />
          SLA da empresa
        </div>
        {renderItem('Primeira resposta', conversation.first_response_due_at, conversation.first_response_at)}
        {renderItem('Resolução', conversation.resolution_due_at, conversation.resolved_at)}
      </div>
    </div>
  )
}

// Contact Panel with Tags and Funnel
function ContactPanel({
  conversation,
  users,
  teams,
  onAssignUser,
  onAssignTeam,
  onUnassign,
  onUnassignTeam,
  onSelectConversation,
  onAvatarClick,
  drawer = false,
  onClose,
}: {
  conversation: Conversation
  users: UserItem[]
  teams: TeamItem[]
  onAssignUser: (userId: string) => void
  onAssignTeam: (teamId: string) => void
  onUnassign: () => void
  onUnassignTeam: () => void
  onSelectConversation: (conversation: Conversation) => void
  onAvatarClick: (url: string, name: string) => void
  drawer?: boolean
  onClose?: () => void
}) {
  const [tags, setTags] = useState<Array<{id: string; name: string; color: string}>>([])
  const [contactTags, setContactTags] = useState<Array<{id: string; name: string; color: string}>>([])
  const [funnels, setFunnels] = useState<Array<{id: string; name: string; stages: Array<{id: string; name: string}>}>>([])
  const [contactDeals, setContactDeals] = useState<ContactDeal[]>([])
  const [contactConversations, setContactConversations] = useState<Conversation[]>([])
  const [showTagSelect, setShowTagSelect] = useState(false)
  const [showFunnelSelect, setShowFunnelSelect] = useState(false)
  const [showAssignUser, setShowAssignUser] = useState(false)
  const [showAssignTeam, setShowAssignTeam] = useState(false)
  const contactPanelRequestRef = useRef(0)

  const loadContactPanelData = async () => {
    const requestId = ++contactPanelRequestRef.current
    if (!conversation.contact_id) {
      if (requestId === contactPanelRequestRef.current) {
        setContactTags([])
        setContactDeals([])
        setContactConversations([])
      }
      return
    }

    const [contactRes, dealsRes, conversationsRes] = await Promise.all([
      api.get(`/contacts/${conversation.contact_id}`).catch(() => null),
      api.get('/deals', { params: { contact_id: conversation.contact_id } }).catch(() => null),
      api.get('/conversations', { params: { contact_id: conversation.contact_id, limit: 100 } }).catch(() => null),
    ])

    if (requestId !== contactPanelRequestRef.current) return
    setContactTags(contactRes?.data?.tags || [])
    setContactDeals((dealsRes?.data?.deals || []).filter((deal: ContactDeal) => deal.status === 'open'))
    setContactConversations(conversationsRes?.data?.conversations || [])
  }

  useEffect(() => {
    api.get('/tags').then(res => setTags(res.data.tags || [])).catch(() => {})
    api.get('/funnels').then(res => setFunnels(res.data.funnels || [])).catch(() => {})
    loadContactPanelData()
  }, [conversation.id])

  const addTag = async (tagId: string) => {
    try {
      await api.post(`/contacts/${conversation.contact_id}/tags`, { tag_id: tagId })
      const tag = tags.find(t => t.id === tagId)
      if (tag) setContactTags(prev => [...prev, tag])
      await loadContactPanelData()
      toast.success('Tag adicionada')
      setShowTagSelect(false)
    } catch {
      toast.error('Erro ao adicionar tag')
    }
  }

  const removeTag = async (tagId: string) => {
    try {
      await api.delete(`/contacts/${conversation.contact_id}/tags/${tagId}`)
      setContactTags(prev => prev.filter(t => t.id !== tagId))
      await loadContactPanelData()
      toast.success('Tag removida')
    } catch {}
  }

  const addToFunnel = async (funnelId: string, stageId: string) => {
    try {
      await api.post('/deals', {
        funnel_id: funnelId,
        stage_id: stageId,
        title: `${conversation.contact_name || 'Contato'} - WhatsApp`,
        value: 0,
        contact_id: conversation.contact_id || '',
      })
      await loadContactPanelData()
      toast.success('Adicionado ao funil!')
      setShowFunnelSelect(false)
    } catch {
      toast.error('Erro ao adicionar ao funil')
    }
  }

  const removeFromFunnel = async (dealId: string) => {
    try {
      await api.put(`/deals/${dealId}`, { status: 'lost', loss_reason: 'Removido do atendimento' })
      setContactDeals(prev => prev.filter(deal => deal.id !== dealId))
      await loadContactPanelData()
      toast.success('Funil removido')
    } catch {
      toast.error('Erro ao remover do funil')
    }
  }

  const assignedUserName = conversation.assigned_to_name || users.find((u) => u.id === conversation.assigned_to)?.name
  const assignedTeamName = conversation.team_name || teams.find((t) => t.id === conversation.team_id)?.name
  const statusLabel =
    conversation.status === 'open' ? 'Aberta' :
    conversation.status === 'pending' ? 'Pendente' :
    conversation.status === 'resolved' ? 'Resolvida' :
    conversation.status === 'in_progress' ? 'Em atendimento' : conversation.status
  const statusClass =
    conversation.status === 'open' ? 'badge-green' :
    conversation.status === 'in_progress' ? 'badge-blue' :
    conversation.status === 'pending' ? 'badge-yellow' : 'badge-gray'

  return (
    <div
      className={clsx(
        'overflow-y-auto border-l border-slate-800 bg-white dark:bg-[#081525] p-4',
        // Below the xl breakpoint the panel was simply hidden, which put tags,
        // funnel and history out of reach on laptops and phones. There it
        // opens as a drawer from the header button instead.
        drawer ? 'fixed inset-y-0 right-0 z-40 w-[min(20rem,100vw)] shadow-2xl' : 'w-80'
      )}
    >
      {drawer && onClose && (
        <button type="button" onClick={onClose} aria-label="Fechar painel do contato" className="mb-2 ml-auto flex rounded-lg p-2 text-gray-400 hover:bg-gray-100 hover:text-gray-600">
          <X size={18} />
        </button>
      )}
      {/* Avatar and name */}
      <div className="text-center mb-4">
        <button
          type="button"
          onClick={() => {
            if (!conversation.contact_avatar_url) return
            const url = conversation.contact_avatar_url.startsWith('/')
              ? `${process.env.NEXT_PUBLIC_API_URL}${conversation.contact_avatar_url}`
              : conversation.contact_avatar_url
            onAvatarClick(url, conversation.contact_name)
          }}
          className={clsx(
            'mx-auto mb-2 flex h-14 w-14 items-center justify-center overflow-hidden rounded-full bg-primary-100',
            conversation.contact_avatar_url && 'cursor-zoom-in transition-opacity hover:opacity-80'
          )}
          aria-label={conversation.contact_avatar_url ? 'Ampliar foto do contato' : undefined}
        >
          {conversation.contact_avatar_url ? (
            <SafeImage
              src={conversation.contact_avatar_url.startsWith('/') ? `${process.env.NEXT_PUBLIC_API_URL}${conversation.contact_avatar_url}` : conversation.contact_avatar_url}
              alt="" className="w-full h-full object-cover"
              fallback={<span className="text-lg font-bold text-primary-700">{conversation.contact_name?.charAt(0)?.toUpperCase() || '?'}</span>}
            />
          ) : (
            <span className="text-primary-700 font-bold text-lg">
              {conversation.contact_name?.charAt(0)?.toUpperCase() || '?'}
            </span>
          )}
        </button>
        <h3 className="font-semibold text-gray-900 text-sm dark:text-white">{conversation.contact_name}</h3>
        <p className="text-xs text-gray-500 dark:text-gray-400">{conversation.contact_phone}</p>
        <p className="text-xs text-gray-500 dark:text-gray-400">Protocolo {conversation.id.slice(0, 8).toUpperCase()}</p>
      </div>

      <div className="space-y-4">
        {/* Status */}
        <div className="rounded-xl border border-slate-700/80 bg-white dark:bg-[#0c1929] p-3">
          <label className="text-xs font-medium text-gray-400 uppercase">Status</label>
          <p className="text-sm mt-2">
            <span className={`badge ${statusClass}`}>{statusLabel}</span>
          </p>
        </div>

        <div className="rounded-xl border border-slate-700/80 bg-white dark:bg-[#0c1929] p-3">
          <label className="text-xs font-medium text-gray-400 uppercase">Canal</label>
          <p className="mt-2 text-sm font-semibold text-gray-900 dark:text-white">{conversation.channel_name || 'WhatsApp'}</p>
        </div>

        <div className="rounded-xl border border-slate-700/80 bg-white dark:bg-[#0c1929] p-3">
          <div className="mb-2 flex items-center justify-between gap-2">
            <label className="text-xs font-medium text-gray-400 uppercase">Histórico de conversas</label>
            <span className="text-[11px] text-gray-400">{contactConversations.length}</span>
          </div>
          <div className="max-h-56 space-y-2 overflow-y-auto pr-1">
            {contactConversations.map((item) => (
              <button
                key={item.id}
                type="button"
                onClick={() => {
                  if (item.id !== conversation.id) onSelectConversation(item)
                }}
                className={clsx(
                  'w-full rounded-lg border px-3 py-2 text-left transition-colors',
                  item.id === conversation.id
                    ? 'border-primary-200 bg-primary-50'
                    : 'border-gray-200 bg-white hover:border-primary-200 hover:bg-primary-50/60 dark:border-gray-800 dark:bg-gray-900'
                )}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate text-xs font-semibold text-gray-800 dark:text-gray-100">
                    {item.channel_name || 'Conversa'}
                  </span>
                  <span className="shrink-0 text-[10px] text-gray-400">
                    {item.last_message_at ? new Date(item.last_message_at).toLocaleDateString('pt-BR') : '-'}
                  </span>
                </div>
                <p className="mt-1 truncate text-xs text-gray-500 dark:text-gray-400">
                  {item.last_message_preview || 'Sem mensagens'}
                </p>
                <span className={clsx(
                  'mt-1 inline-flex rounded-full px-2 py-0.5 text-[10px] font-medium',
                  item.status === 'resolved' ? 'bg-gray-100 text-gray-600' :
                  item.status === 'in_progress' ? 'bg-blue-100 text-blue-700' :
                  item.status === 'pending' ? 'bg-yellow-100 text-yellow-700' :
                  'bg-green-100 text-green-700'
                )}>
                  {item.status === 'resolved' ? 'Resolvida' :
                   item.status === 'in_progress' ? 'Em atendimento' :
                   item.status === 'pending' ? 'Pendente' : 'Aberta'}
                </span>
              </button>
            ))}
            {contactConversations.length === 0 && (
              <p className="text-xs text-gray-400">Nenhum histórico encontrado</p>
            )}
          </div>
        </div>

        <div className="rounded-xl border border-slate-700/80 bg-white dark:bg-[#0c1929] p-3">
          <div className="flex items-center justify-between gap-2">
            <label className="text-xs font-medium text-gray-400 uppercase">Atendente</label>
            {assignedUserName && (
              <button
                onClick={onUnassign}
                className="text-xs text-red-500 hover:text-red-700 font-medium"
              >
                Desatribuir
              </button>
            )}
          </div>
          <p className="mt-2 text-sm font-semibold text-gray-900 dark:text-white">
            {assignedUserName || 'Sem atendente atribuido'}
          </p>
        </div>

        {/* Assign to User */}
        <div>
          <div className="flex items-center justify-between mb-2">
            <label className="text-xs font-medium text-gray-400 uppercase">Atribuir a Técnico</label>
            <div className="flex items-center gap-2">
              {assignedUserName && (
                <button onClick={onUnassign} className="text-xs font-medium text-red-500 hover:text-red-700">
                  Desatribuir
                </button>
              )}
              <button
                onClick={() => { setShowAssignUser(!showAssignUser); setShowAssignTeam(false) }}
                className="text-xs text-primary-600 hover:text-primary-700"
              >
                {showAssignUser ? 'Fechar' : assignedUserName ? 'Trocar' : 'Selecionar'}
              </button>
            </div>
          </div>
          <p className="mb-2 rounded-lg bg-gray-50 px-3 py-2 text-sm font-medium text-gray-800 dark:bg-gray-950 dark:text-gray-100">
            {assignedUserName || 'Nenhum tecnico selecionado'}
          </p>
          {showAssignUser && (
            <div className="p-2 bg-gray-50 rounded-lg space-y-1 max-h-40 overflow-y-auto">
              {users.map(u => (
                <button
                  key={u.id}
                  onClick={() => { onAssignUser(u.id); setShowAssignUser(false) }}
                  className="w-full text-left px-2 py-1.5 text-xs rounded hover:bg-white flex items-center gap-2"
                >
                  <div className="w-6 h-6 bg-primary-100 rounded-full flex items-center justify-center flex-shrink-0">
                    <span className="text-primary-700 text-[10px] font-medium">{u.name.charAt(0)}</span>
                  </div>
                  <span className="truncate">{u.name}</span>
                  {u.is_online && <div className="w-2 h-2 bg-green-500 rounded-full ml-auto flex-shrink-0" />}
                </button>
              ))}
              {users.length === 0 && (
                <p className="text-xs text-gray-400 px-2">Nenhum técnico disponível</p>
              )}
            </div>
          )}
        </div>

        {/* Assign to Team */}
        <div>
          <div className="flex items-center justify-between mb-2">
            <label className="text-xs font-medium text-gray-400 uppercase">Atribuir a Time</label>
            <div className="flex items-center gap-2">
              {assignedTeamName && (
                <button onClick={onUnassignTeam} className="text-xs font-medium text-red-500 hover:text-red-700">
                  Desatribuir
                </button>
              )}
              <button
                onClick={() => { setShowAssignTeam(!showAssignTeam); setShowAssignUser(false) }}
                className="text-xs text-primary-600 hover:text-primary-700"
              >
                {showAssignTeam ? 'Fechar' : assignedTeamName ? 'Trocar' : 'Selecionar'}
              </button>
            </div>
          </div>
          <p className="mb-2 rounded-lg bg-gray-50 px-3 py-2 text-sm font-medium text-gray-800 dark:bg-gray-950 dark:text-gray-100">
            {assignedTeamName || 'Nenhum time selecionado'}
          </p>
          {showAssignTeam && (
            <div className="p-2 bg-gray-50 rounded-lg space-y-1 max-h-40 overflow-y-auto">
              {teams.map(t => (
                <button
                  key={t.id}
                  onClick={() => { onAssignTeam(t.id); setShowAssignTeam(false) }}
                  className="w-full text-left px-2 py-1.5 text-xs rounded hover:bg-white flex items-center gap-2"
                >
                  <div className="w-6 h-6 bg-orange-100 rounded-full flex items-center justify-center flex-shrink-0">
                    <UsersRound size={12} className="text-orange-600" />
                  </div>
                  <span className="truncate">{t.name}</span>
                  <span className="text-gray-400 ml-auto text-[10px]">{t.member_count} membros</span>
                </button>
              ))}
              {teams.length === 0 && (
                <p className="text-xs text-gray-400 px-2">Nenhum time criado</p>
              )}
            </div>
          )}
        </div>

        {/* Tags */}
        <div>
          <div className="flex items-center justify-between mb-2">
            <label className="text-xs font-medium text-gray-400 uppercase">Tags</label>
            <button
              onClick={() => setShowTagSelect(!showTagSelect)}
              className="text-xs text-primary-600 hover:text-primary-700"
            >
              + Adicionar
            </button>
          </div>

          {/* Tag selector */}
          {showTagSelect && (
            <div className="mb-2 p-2 bg-gray-50 rounded-lg space-y-1 max-h-32 overflow-y-auto">
              {tags.filter(t => !contactTags.find(ct => ct.id === t.id)).map(tag => (
                <button
                  key={tag.id}
                  onClick={() => addTag(tag.id)}
                  className="w-full text-left px-2 py-1 text-xs rounded hover:bg-white flex items-center gap-2"
                >
                  <span className="w-2 h-2 rounded-full" style={{ backgroundColor: tag.color }} />
                  {tag.name}
                </button>
              ))}
              {tags.filter(t => !contactTags.find(ct => ct.id === t.id)).length === 0 && (
                <p className="text-xs text-gray-400 px-2">Todas as tags já adicionadas</p>
              )}
            </div>
          )}

          {/* Contact tags */}
          <div className="flex flex-wrap gap-1">
            {contactTags.map(tag => (
              <span
                key={tag.id}
                className="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-xs font-medium"
                style={{ backgroundColor: tag.color + '20', color: tag.color }}
              >
                {tag.name}
                <button onClick={() => removeTag(tag.id)} className="opacity-50 hover:opacity-100">×</button>
              </span>
            ))}
            {contactTags.length === 0 && !showTagSelect && (
              <p className="text-xs text-gray-400">Sem tags</p>
            )}
          </div>
        </div>

        {/* Funnel */}
        <div>
          <div className="flex items-center justify-between mb-2">
            <label className="text-xs font-medium text-gray-400 uppercase">Funil de Vendas</label>
            <button
              onClick={() => setShowFunnelSelect(!showFunnelSelect)}
              className="text-xs text-primary-600 hover:text-primary-700"
            >
              + Adicionar
            </button>
          </div>

          {showFunnelSelect && (
            <div className="p-2 bg-gray-50 rounded-lg space-y-2 max-h-48 overflow-y-auto">
              {funnels.map(funnel => (
                <div key={funnel.id}>
                  <p className="text-xs font-medium text-gray-700 mb-1">{funnel.name}</p>
                  <div className="space-y-0.5 pl-2">
                    {(funnel.stages || []).map(stage => (
                      <button
                        key={stage.id}
                        onClick={() => addToFunnel(funnel.id, stage.id)}
                        className="w-full text-left px-2 py-1 text-xs rounded hover:bg-white text-gray-600"
                      >
                        → {stage.name}
                      </button>
                    ))}
                  </div>
                </div>
              ))}
              {funnels.length === 0 && (
                <p className="text-xs text-gray-400">Nenhum funil criado</p>
              )}
            </div>
          )}

          <div className="mt-2 space-y-2">
            {contactDeals.map((deal) => (
              <div key={deal.id} className="rounded-lg border border-gray-200 bg-gray-50 px-3 py-2 dark:border-gray-800 dark:bg-gray-950">
                <div className="flex items-start justify-between gap-2">
                  <div className="min-w-0">
                    <p className="truncate text-sm font-semibold text-gray-900 dark:text-white">
                      {deal.funnel_name || 'Funil'}
                    </p>
                    <p className="text-xs text-gray-500 dark:text-gray-400">
                      {deal.stage_name || 'Etapa'} · {deal.title}
                    </p>
                  </div>
                  <button
                    onClick={() => removeFromFunnel(deal.id)}
                    className="shrink-0 text-xs font-medium text-red-500 hover:text-red-700"
                  >
                    Remover
                  </button>
                </div>
              </div>
            ))}
            {contactDeals.length === 0 && !showFunnelSelect && (
              <p className="text-xs text-gray-400">Sem funil vinculado</p>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}

function PresenceBadge({ user }: { user: UserItem }) {
  const presence = presenceOf(user)
  const meta = presenceMeta[presence]
  return (
    <span className="ml-auto flex items-center gap-1.5 text-xs text-gray-400" title={meta.hint}>
      <span className={clsx('h-2 w-2 rounded-full', meta.dot)} />
      {meta.label}
    </span>
  )
}
