'use client'

import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import toast from 'react-hot-toast'
import { X } from 'lucide-react'
import api from '@/lib/api'

type Config = Record<string, any>
type Props = { config: Config; onUpdate: (config: Config) => void; onRemoveOption?: (key: 'options' | 'buttons', index: number) => void }
type Person = { id: string; name: string; email: string }
type Funnel = { id: string; name: string; stages?: { id: string; name: string }[] }

const VARIABLES = '{{nome}}, {{telefone}}, {{email}}, {{empresa}}, {{atendente}}, {{protocolo}} e as respostas salvas'
const MAX_MEDIA_BYTES = 10 * 1024 * 1024

const MEDIA_ACCEPT: Record<string, string> = {
  send_image: 'image/*',
  send_audio: 'audio/*',
  send_video: 'video/*',
  send_document: '.pdf,.doc,.docx,.xls,.xlsx,.txt,.zip',
}

const WEEKDAYS = ['Segunda', 'Terça', 'Quarta', 'Quinta', 'Sexta', 'Sábado', 'Domingo']

function Label({ children }: { children: React.ReactNode }) {
  return <span className="mb-1 block text-xs font-medium text-gray-600">{children}</span>
}

function Help({ children }: { children: React.ReactNode }) {
  return <div className="rounded-lg bg-blue-50 p-3 text-xs text-blue-700">{children}</div>
}

function TextField({ label, value, onChange, placeholder }: { label: string; value?: string; onChange: (value: string) => void; placeholder?: string }) {
  return (
    <label className="block">
      <Label>{label}</Label>
      <input type="text" value={value || ''} onChange={(e) => onChange(e.target.value)} className="input text-sm" placeholder={placeholder} />
    </label>
  )
}

function MessageField({ label, value, onChange, placeholder }: { label: string; value?: string; onChange: (value: string) => void; placeholder?: string }) {
  return (
    <label className="block">
      <Label>{label}</Label>
      <textarea value={value || ''} onChange={(e) => onChange(e.target.value)} className="input resize-none text-sm" rows={3} placeholder={placeholder} />
      <span className="mt-1 block text-xs text-gray-400">Variáveis: {VARIABLES}</span>
    </label>
  )
}

function MediaSettings({ nodeType, config, onUpdate }: Props & { nodeType: string }) {
  const [uploading, setUploading] = useState(false)
  const key = nodeType === 'send_audio' ? 'audio_url' : 'media_url'

  const upload = (file?: File) => {
    if (!file) return
    if (file.size > MAX_MEDIA_BYTES) {
      toast.error('Arquivo maior que o limite de 10 MB')
      return
    }
    setUploading(true)
    const reader = new FileReader()
    reader.onerror = () => {
      setUploading(false)
      toast.error('Não foi possível ler o arquivo')
    }
    reader.onload = async () => {
      try {
        const response = await api.post('/bot-flows/media', { media_base64: reader.result, file_name: file.name })
        onUpdate({ [key]: response.data.url, file_name: file.name })
        toast.success('Arquivo enviado. Salve o fluxo para usar')
      } catch (error: any) {
        toast.error(error.response?.data?.error || 'Erro ao enviar arquivo')
      } finally {
        setUploading(false)
      }
    }
    reader.readAsDataURL(file)
  }

  return (
    <div className="space-y-3">
      <label className="block">
        <Label>Escolher arquivo (até 10 MB)</Label>
        <input
          type="file"
          accept={MEDIA_ACCEPT[nodeType]}
          disabled={uploading}
          onChange={(e) => { upload(e.target.files?.[0]); e.target.value = '' }}
          className="block w-full text-xs text-gray-600"
        />
        {uploading && <span className="mt-1 block text-xs text-gray-500">Enviando...</span>}
      </label>
      <TextField label="Ou endereço (link) do arquivo" value={config[key]} onChange={(value) => onUpdate({ [key]: value })} placeholder="https://..." />
      {nodeType === 'send_document' && (
        <TextField label="Nome do arquivo para o cliente" value={config.file_name} onChange={(value) => onUpdate({ file_name: value })} placeholder="tabela-de-precos.pdf" />
      )}
      {nodeType !== 'send_audio' && (
        <MessageField label="Legenda (opcional)" value={config.caption} onChange={(value) => onUpdate({ caption: value })} />
      )}
      {!config[key] && <p className="text-xs text-yellow-600">Sem arquivo, este bloco não envia nada.</p>}
    </div>
  )
}

export function RemoveOptionButton({ position, onClick }: { position: number; onClick: () => void }) {
  return (
    <button type="button" onClick={onClick} title="Remover opção e a ligação dela" aria-label={`Remover opção ${position}`} className="shrink-0 rounded p-1 text-gray-400 hover:text-red-600">
      <X size={14} />
    </button>
  )
}

function ListSettings({ config, onUpdate, onRemoveOption }: Props) {
  const options: string[] = config.options?.length ? config.options : ['']
  return (
    <div className="space-y-3">
      <MessageField label="Mensagem" value={config.message} onChange={(value) => onUpdate({ message: value })} placeholder="Escolha uma opção:" />
      <div>
        <Label>Opções</Label>
        {options.map((option, index) => (
          <div key={index} className="mb-1 flex items-center gap-1">
            <input
              type="text"
              value={option}
              aria-label={`Opção ${index + 1}`}
              onChange={(e) => onUpdate({ options: options.map((item, i) => (i === index ? e.target.value : item)) })}
              className="input text-sm"
              placeholder={`Opção ${index + 1}`}
            />
            {options.length > 1 && onRemoveOption && <RemoveOptionButton position={index + 1} onClick={() => onRemoveOption('options', index)} />}
          </div>
        ))}
        <button type="button" onClick={() => onUpdate({ options: [...options, ''] })} className="text-xs font-medium text-primary-600 hover:text-primary-700">
          + Adicionar opção
        </button>
      </div>
      <Help>O cliente recebe a lista numerada e responde com o número. Ligue uma saída para cada opção.</Help>
    </div>
  )
}

function StageSelect({ config, onUpdate, emptyLabel }: Props & { emptyLabel: string }) {
  const { data: funnels = [], isError } = useQuery({
    queryKey: ['automation-node-funnels'],
    queryFn: async () => ((await api.get('/funnels')).data.funnels || []) as Funnel[],
  })
  return (
    <label className="block">
      <Label>Etapa do funil</Label>
      <select value={config.stage_id || ''} onChange={(e) => onUpdate({ stage_id: e.target.value })} className="input text-sm">
        <option value="">{emptyLabel}</option>
        {funnels.map((funnel) => (
          <optgroup key={funnel.id} label={funnel.name}>
            {(funnel.stages || []).map((stage) => <option key={stage.id} value={stage.id}>{stage.name}</option>)}
          </optgroup>
        ))}
      </select>
      {isError && <span className="mt-1 block text-xs text-red-600">Não foi possível carregar os funis.</span>}
    </label>
  )
}

function CampaignTrigger({ config, onUpdate }: Props) {
  const { data: campaigns = [], isError } = useQuery({
    queryKey: ['automation-node-campaigns'],
    queryFn: async () => ((await api.get('/campaigns')).data.campaigns || []) as { id: string; name: string }[],
  })
  return (
    <div className="space-y-3">
      <label className="block">
        <Label>Campanha</Label>
        <select value={config.campaign_id || ''} onChange={(e) => onUpdate({ campaign_id: e.target.value })} className="input text-sm">
          <option value="">Qualquer campanha</option>
          {campaigns.map((campaign) => <option key={campaign.id} value={campaign.id}>{campaign.name}</option>)}
        </select>
        {isError && <span className="mt-1 block text-xs text-red-600">Não foi possível carregar as campanhas.</span>}
      </label>
      <Help>Ativa na primeira resposta do cliente, até 7 dias depois do envio da campanha.</Help>
    </div>
  )
}

function YesNoHelp() {
  return <Help>Conecte duas saídas: a 1ª é ENTÃO (verdadeiro) e a 2ª é SENÃO (falso).</Help>
}

// Comma-separated in the settings ("Segunda, Terça"), which is what the engine reads.
export function WeekdayPicker({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  const selected = WEEKDAYS.filter((day) => value.toLowerCase().includes(day.toLowerCase().slice(0, 3)))
  return (
    <div className="flex flex-wrap gap-x-4 gap-y-2">
      {WEEKDAYS.map((day) => (
        <label key={day} className="flex items-center gap-1.5 text-sm text-gray-700">
          <input
            type="checkbox"
            checked={selected.includes(day)}
            onChange={(e) => onChange(WEEKDAYS.filter((item) => (item === day ? e.target.checked : selected.includes(item))).join(', '))}
          />
          {day}
        </label>
      ))}
    </div>
  )
}

const SETTINGS: Record<string, (props: Props & { nodeType: string; users: Person[] }) => React.ReactNode> = {
  send_image: MediaSettings,
  send_audio: MediaSettings,
  send_video: MediaSettings,
  send_document: MediaSettings,
  send_list: ListSettings,
  trigger_campaign_replied: CampaignTrigger,
  trigger_new_conversation: () => <Help>💬 Ativa quando um cliente começa uma nova conversa.</Help>,
  trigger_contact_created: () => <Help>👤 Ativa quando um contato novo manda a primeira mensagem. Contatos importados ou cadastrados à mão só ativam quando escreverem.</Help>,
  trigger_tag_added: ({ config, onUpdate }) => (
    <div className="space-y-3">
      <TextField label="Nome da tag" value={config.tag_name} onChange={(value) => onUpdate({ tag_name: value })} placeholder="Vazio = qualquer tag" />
      <Help>🏷️ Ativa quando um atendente adiciona a tag. O contato precisa ter uma conversa aberta para receber as mensagens.</Help>
    </div>
  ),
  trigger_funnel_stage: ({ config, onUpdate }) => (
    <div className="space-y-3">
      <StageSelect config={config} onUpdate={onUpdate} emptyLabel="Qualquer etapa" />
      <Help>📊 Ativa quando uma oportunidade entra nesta etapa. O contato precisa ter uma conversa aberta para receber as mensagens.</Help>
    </div>
  ),
  condition_tag: ({ config, onUpdate }) => (
    <div className="space-y-3">
      <TextField label="Nome da tag" value={config.value || config.tag_name} onChange={(value) => onUpdate({ value, tag_name: value })} placeholder="cliente-vip" />
      <YesNoHelp />
    </div>
  ),
  condition_contact_field: ({ config, onUpdate }) => {
    const operator = config.operator || 'contains'
    return (
      <div className="space-y-3">
        <label className="block">
          <Label>Campo do contato</Label>
          <select value={config.contact_field || 'name'} onChange={(e) => onUpdate({ contact_field: e.target.value })} className="input text-sm">
            <option value="name">Nome</option>
            <option value="email">E-mail</option>
            <option value="phone">Telefone</option>
            <option value="company_name">Empresa</option>
            <option value="city">Cidade</option>
            <option value="state">Estado</option>
            <option value="origin">Origem</option>
            <option value="notes">Observações</option>
          </select>
        </label>
        <label className="block">
          <Label>Comparação</Label>
          <select value={operator} onChange={(e) => onUpdate({ operator: e.target.value })} className="input text-sm">
            <option value="contains">Contém</option>
            <option value="not_contains">Não contém</option>
            <option value="equals">É igual a</option>
            <option value="not_equals">É diferente de</option>
            <option value="starts_with">Começa com</option>
            <option value="is_empty">Está vazio</option>
            <option value="is_not_empty">Está preenchido</option>
          </select>
        </label>
        {operator !== 'is_empty' && operator !== 'is_not_empty' && (
          <TextField label="Valor" value={config.value} onChange={(value) => onUpdate({ value })} />
        )}
        <YesNoHelp />
      </div>
    )
  },
  action_change_funnel: ({ config, onUpdate }) => (
    <div className="space-y-3">
      <StageSelect config={config} onUpdate={onUpdate} emptyLabel="Selecione a etapa" />
      <Help>Move a oportunidade aberta do contato para esta etapa.</Help>
    </div>
  ),
  action_create_deal: ({ config, onUpdate }) => (
    <div className="space-y-3">
      <StageSelect config={config} onUpdate={onUpdate} emptyLabel="Selecione a etapa" />
      <TextField label="Título" value={config.title} onChange={(value) => onUpdate({ title: value })} placeholder="Interesse de {{nome}}" />
      <TextField label="Valor (R$, opcional)" value={config.value} onChange={(value) => onUpdate({ value })} placeholder="1.500,00" />
      <Help>Se o contato já tiver uma oportunidade aberta neste funil, outra não é criada.</Help>
    </div>
  ),
  action_send_notification: ({ config, onUpdate, users }) => (
    <div className="space-y-3">
      <MessageField label="Aviso para a equipe" value={config.message} onChange={(value) => onUpdate({ message: value })} placeholder="{{nome}} pediu atendimento urgente" />
      <label className="block">
        <Label>Avisar</Label>
        <select value={config.agent_id || ''} onChange={(e) => onUpdate({ agent_id: e.target.value })} className="input text-sm">
          <option value="">Toda a equipe com acesso à conversa</option>
          {users.map((user) => <option key={user.id} value={user.id}>{user.name}</option>)}
        </select>
      </label>
      <Help>🔔 O aviso aparece na tela e fica como nota interna na conversa. O cliente não vê.</Help>
    </div>
  ),
}

export const hasBlockSettings = (nodeType: string) => nodeType in SETTINGS

export function BlockSettings(props: Props & { nodeType: string; users: Person[] }) {
  const Settings = SETTINGS[props.nodeType]
  // The key keeps one block's upload state from showing in another's panel.
  return Settings ? <Settings key={props.nodeType} {...props} /> : null
}
