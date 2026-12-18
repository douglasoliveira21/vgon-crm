'use client'

import { useEffect, useState } from 'react'
import api from '@/lib/api'
import { useQuery } from '@tanstack/react-query'
import toast from 'react-hot-toast'
import { Plus, DollarSign, Users, Pencil, Trash2, Trophy, Undo2, X } from 'lucide-react'
import { useAuthStore } from '@/store/auth'

interface FunnelStage {
  id: string
  name: string
  color: string
  position: number
  deal_count: number
  deal_value: number
  is_won: boolean
  is_lost: boolean
}

interface Funnel {
  id: string
  name: string
  description?: string
  is_default: boolean
  is_active: boolean
  stages: FunnelStage[]
}

interface Deal {
  id: string
  title: string
  value: number
  status: string
  loss_reason?: string
  stage_id: string
  contact_name?: string
  assigned_to_name?: string
}

// Roles that may only look at the funnel; the server refuses their changes.
const VIEW_ONLY_ROLES = ['agent', 'finance']

export default function FunnelsPage() {
  const { user } = useAuthStore()
  const canEdit = !!user && !VIEW_ONLY_ROLES.includes(user.role_slug)
  const [editingDeal, setEditingDeal] = useState<Deal | null>(null)
  const [selectedFunnelId, setSelectedFunnelId] = useState('')
  const [showCreateFunnel, setShowCreateFunnel] = useState(false)
  const [editingFunnel, setEditingFunnel] = useState<Funnel | null>(null)
  const [showCreateDeal, setShowCreateDeal] = useState(false)
  const [targetStageId, setTargetStageId] = useState('')
  const [dragDealId, setDragDealId] = useState<string | null>(null)

  const {
    data: funnels = [],
    isLoading: loading,
    refetch: fetchFunnels,
  } = useQuery({
    queryKey: ['funnels'],
    queryFn: async () => {
      const response = await api.get('/funnels')
      return (response.data.funnels || []) as Funnel[]
    },
  })

  useEffect(() => {
    if (funnels.length > 0 && !funnels.some((funnel) => funnel.id === selectedFunnelId)) {
      setSelectedFunnelId(funnels[0].id)
    }
  }, [funnels, selectedFunnelId])

  const selectedFunnel = funnels.find((f) => f.id === selectedFunnelId) || null

  const { data: deals = [], refetch: fetchDealsQuery } = useQuery({
    queryKey: ['deals', selectedFunnelId],
    queryFn: async () => {
      const response = await api.get('/deals', { params: { funnel_id: selectedFunnelId } })
      return (response.data.deals || []) as Deal[]
    },
    enabled: !!selectedFunnelId,
  })

  const fetchDeals = (funnelId: string) => {
    setSelectedFunnelId(funnelId)
  }

  const createDeal = async (data: { title: string; value: number; contact_id: string; contact_name: string }) => {
    if (!selectedFunnel || !targetStageId) return
    try {
      await api.post('/deals', {
        funnel_id: selectedFunnel.id,
        stage_id: targetStageId,
        title: data.title,
        value: data.value,
        contact_id: data.contact_id || undefined,
      })
      toast.success('Oportunidade criada')
      setShowCreateDeal(false)
      fetchDealsQuery()
      fetchFunnels()
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao criar')
    }
  }

  const updateDeal = async (data: { title: string; value: number }) => {
    if (!editingDeal) return
    try {
      await api.put(`/deals/${editingDeal.id}`, { title: data.title, value: data.value })
      toast.success('Oportunidade atualizada')
      setEditingDeal(null)
      fetchDealsQuery()
      fetchFunnels()
    } catch (error: any) {
      toast.error(error.response?.data?.error || 'Erro ao salvar a oportunidade')
    }
  }

  const moveDeal = async (dealId: string, newStageId: string) => {
    try {
      await api.put(`/deals/${dealId}/stage`, { stage_id: newStageId })
      fetchDealsQuery()
      fetchFunnels() // Update counts
    } catch {
      toast.error('Erro ao mover')
    }
  }

  const setDealWon = async (dealId: string, won: boolean) => {
    try {
      await api.put(`/deals/${dealId}`, { status: won ? 'won' : 'open' })
      toast.success(won ? 'Venda registrada' : 'Oportunidade reaberta')
      fetchDealsQuery()
      fetchFunnels()
    } catch {
      toast.error('Erro ao atualizar a oportunidade')
    }
  }

  const deleteDeal = async (dealId: string) => {
    if (!confirm('Remover esta oportunidade?')) return
    try {
      await api.put(`/deals/${dealId}`, { status: 'lost', loss_reason: 'Removido' })
      toast.success('Oportunidade removida')
      fetchDealsQuery()
      fetchFunnels()
    } catch {
      toast.error('Erro ao remover')
    }
  }

  const deleteFunnel = async (funnelId: string) => {
    const funnelName = funnels.find((f) => f.id === funnelId)?.name || 'este funil'
    const count = deals.length
    const warning = count
      ? `Remover o funil "${funnelName}"? ${count === 1 ? 'O negócio dele também será apagado' : `Os ${count} negócios dele também serão apagados`} e não será possível recuperar.`
      : `Remover o funil "${funnelName}"?`
    if (!confirm(warning)) return
    try {
      await api.delete(`/funnels/${funnelId}`)
      toast.success('Funil removido')
      fetchFunnels()
    } catch {
      toast.error('Erro ao remover')
    }
  }

  // Drag and drop
  const handleDragStart = (dealId: string) => {
    setDragDealId(dealId)
  }

  const handleDragOver = (e: React.DragEvent) => {
    e.preventDefault()
  }

  const handleDrop = (e: React.DragEvent, stageId: string) => {
    e.preventDefault()
    if (dragDealId) {
      moveDeal(dragDealId, stageId)
      setDragDealId(null)
    }
  }

  const totalValue = deals.filter(d => d.status === 'open').reduce((sum, d) => sum + d.value, 0)

  return (
    <div className="app-surface flex h-[calc(100dvh-3.5rem)] flex-col p-4 sm:p-6 md:h-screen">
      {/* Header */}
      <div className="mb-4 flex flex-shrink-0 flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h1 className="text-2xl font-bold tracking-tight text-gray-900 dark:text-white sm:text-[28px]">Funil de Vendas</h1>
          <div className="flex items-center gap-4 mt-2">
            {funnels.map((funnel) => (
              <button
                key={funnel.id}
                onClick={() => fetchDeals(funnel.id)}
                className={`px-3 py-1.5 rounded-lg text-sm font-medium transition-colors ${
                  selectedFunnel?.id === funnel.id
                    ? 'bg-primary-100 text-primary-700'
                    : 'text-gray-500 hover:bg-gray-100'
                }`}
              >
                {funnel.name}
              </button>
            ))}
            {canEdit && <button
              onClick={() => setShowCreateFunnel(true)}
              className="px-3 py-1.5 rounded-lg text-sm font-medium text-gray-400 hover:text-gray-600 hover:bg-gray-100"
            >
              + Novo funil
            </button>}
          </div>
        </div>
        <div className="flex items-center gap-4">
          <div className="text-right">
            <p className="text-xs text-gray-400">Total em negociação</p>
            <p className="text-lg font-bold text-green-600">
              R$ {totalValue.toLocaleString('pt-BR', { minimumFractionDigits: 2 })}
            </p>
          </div>
          {canEdit && selectedFunnel && (
            <button
              onClick={() => setEditingFunnel(selectedFunnel)}
              className="p-2 text-gray-400 hover:text-primary-600 rounded-lg hover:bg-gray-100"
              title="Editar funil e etapas"
              aria-label="Editar funil e etapas"
            >
              <Pencil size={18} />
            </button>
          )}
          {canEdit && selectedFunnel && (
            <button
              onClick={() => deleteFunnel(selectedFunnel.id)}
              className="p-2 text-gray-400 hover:text-red-500 rounded-lg hover:bg-red-50"
              title="Remover funil"
            >
              <Trash2 size={18} />
            </button>
          )}
        </div>
      </div>

      {/* Kanban Board */}
      {selectedFunnel && (
        <div className="flex-1 overflow-x-auto">
          <div className="flex gap-4 h-full min-w-max pb-4">
            {(selectedFunnel.stages || []).map((stage) => {
              const stageDeals = deals.filter((d) => d.stage_id === stage.id && (
                d.status === 'open' || d.status === 'won' || (stage.is_lost && d.status === 'lost' && d.loss_reason !== 'Removido')
              ))
              const stageValue = stageDeals.reduce((sum, d) => sum + d.value, 0)

              return (
                <div
                  key={stage.id}
                  className="w-72 flex-shrink-0 flex flex-col"
                  onDragOver={handleDragOver}
                  onDrop={(e) => handleDrop(e, stage.id)}
                >
                  {/* Stage Header */}
                  <div className="bg-white rounded-t-xl border border-gray-200 p-4">
                    <div className="flex items-center justify-between">
                      <div className="flex items-center gap-2">
                        <div className="w-3 h-3 rounded-full" style={{ backgroundColor: stage.color }} />
                        <h3 className="font-medium text-gray-900 text-sm">{stage.name}</h3>
                        <span className="text-xs text-gray-400 bg-gray-100 px-1.5 py-0.5 rounded">
                          {stageDeals.length}
                        </span>
                      </div>
                    </div>
                    {stageValue > 0 && (
                      <p className="text-xs text-gray-500 mt-1 flex items-center gap-1">
                        <DollarSign size={12} />
                        R$ {stageValue.toLocaleString('pt-BR', { minimumFractionDigits: 2 })}
                      </p>
                    )}
                  </div>

                  {/* Cards */}
                  <div className="flex-1 bg-gray-50 border-x border-b border-gray-200 rounded-b-xl p-3 space-y-2 overflow-y-auto">
                    {stageDeals.map((deal) => (
                      <div
                        key={deal.id}
                        draggable={canEdit}
                        onDragStart={() => handleDragStart(deal.id)}
                        className="bg-white rounded-lg border border-gray-100 p-3 shadow-sm hover:shadow-md transition-shadow"
                        style={canEdit ? { cursor: 'grab' } : undefined}
                      >
                        <div className="flex items-start justify-between">
                          <h4 className="text-sm font-medium text-gray-900 flex-1">{deal.title}</h4>
                          {canEdit && <>
                            <button
                              onClick={() => setEditingDeal(deal)}
                              className="p-1 text-gray-300 hover:text-primary-600"
                              title="Editar oportunidade"
                              aria-label={`Editar ${deal.title}`}
                            >
                              <Pencil size={12} />
                            </button>
                            <button
                              onClick={() => deleteDeal(deal.id)}
                              className="p-1 text-gray-300 hover:text-red-500"
                              title="Remover oportunidade"
                              aria-label={`Remover ${deal.title}`}
                            >
                              <X size={12} />
                            </button>
                          </>}
                        </div>
                        {deal.contact_name && (
                          <p className="text-xs text-gray-500 flex items-center gap-1 mt-1">
                            <Users size={10} /> {deal.contact_name}
                          </p>
                        )}
                        {deal.value > 0 && (
                          <p className="text-sm font-semibold text-green-600 mt-2">
                            R$ {deal.value.toLocaleString('pt-BR', { minimumFractionDigits: 2 })}
                          </p>
                        )}
                        {deal.status === 'won' ? (
                          <div className="mt-2 flex items-center justify-between">
                            <span className="inline-flex items-center gap-1 rounded-full bg-green-100 px-2 py-0.5 text-xs font-medium text-green-700">
                              <Trophy size={10} /> Venda ganha
                            </span>
                            {canEdit && !stage.is_won && (
                              <button onClick={() => setDealWon(deal.id, false)} className="inline-flex items-center gap-1 text-xs text-gray-400 hover:text-gray-600">
                                <Undo2 size={10} /> Reabrir
                              </button>
                            )}
                          </div>
                        ) : canEdit && deal.status === 'open' && (
                          <button onClick={() => setDealWon(deal.id, true)} className="mt-2 inline-flex items-center gap-1 text-xs font-medium text-green-600 hover:text-green-700">
                            <Trophy size={10} /> Marcar como ganha
                          </button>
                        )}
                        {deal.assigned_to_name && (
                          <div className="mt-2 flex items-center gap-1">
                            <div className="w-5 h-5 bg-primary-100 rounded-full flex items-center justify-center">
                              <span className="text-primary-700 text-[10px] font-medium">
                                {deal.assigned_to_name.charAt(0)}
                              </span>
                            </div>
                            <span className="text-xs text-gray-400">{deal.assigned_to_name}</span>
                          </div>
                        )}
                      </div>
                    ))}

                    {/* Add card button */}
                    {canEdit && <button
                      onClick={() => { setTargetStageId(stage.id); setShowCreateDeal(true) }}
                      className="w-full p-2 border border-dashed border-gray-300 rounded-lg text-gray-400 text-xs hover:border-primary-400 hover:text-primary-500 transition-colors"
                    >
                      + Adicionar
                    </button>}
                  </div>
                </div>
              )
            })}
          </div>
        </div>
      )}

      {funnels.length === 0 && !loading && (
        <div className="flex-1 flex items-center justify-center">
          <div className="text-center">
            <DollarSign size={40} className="text-gray-300 mx-auto mb-4" />
            <p className="text-gray-500 mb-4">Nenhum funil criado</p>
            {canEdit && <button onClick={() => setShowCreateFunnel(true)} className="btn-primary inline-flex">
              <Plus size={18} /> Criar primeiro funil
            </button>}
          </div>
        </div>
      )}

      {/* Create Funnel Modal */}
      {showCreateFunnel && (
        <CreateFunnelModal
          onClose={() => setShowCreateFunnel(false)}
          onCreated={() => { setShowCreateFunnel(false); fetchFunnels() }}
        />
      )}

      {editingFunnel && (
        <CreateFunnelModal
          key={editingFunnel.id}
          funnel={editingFunnel}
          onClose={() => setEditingFunnel(null)}
          onCreated={() => { setEditingFunnel(null); fetchFunnels(); fetchDealsQuery() }}
        />
      )}

      {/* Create Deal Modal */}
      {showCreateDeal && (
        <DealModal
          onClose={() => setShowCreateDeal(false)}
          onSaved={createDeal}
        />
      )}
      {editingDeal && (
        <DealModal
          key={editingDeal.id}
          deal={editingDeal}
          onClose={() => setEditingDeal(null)}
          onSaved={updateDeal}
        />
      )}
    </div>
  )
}

type StageDraft = { id?: string; name: string; color: string; is_won: boolean; is_lost: boolean; deal_count?: number }

function CreateFunnelModal({ funnel, onClose, onCreated }: { funnel?: Funnel; onClose: () => void; onCreated: () => void }) {
  const [name, setName] = useState(funnel?.name || '')
  const [stages, setStages] = useState<StageDraft[]>(funnel ? [...funnel.stages].sort((a, b) => a.position - b.position).map((s) => ({
    id: s.id, name: s.name, color: s.color || '#6B7280', is_won: s.is_won, is_lost: s.is_lost, deal_count: s.deal_count,
  })) : [
    { name: 'Novo Lead', color: '#3B82F6', is_won: false, is_lost: false },
    { name: 'Qualificação', color: '#F59E0B', is_won: false, is_lost: false },
    { name: 'Proposta', color: '#8B5CF6', is_won: false, is_lost: false },
    { name: 'Venda ganha', color: '#10B981', is_won: true, is_lost: false },
  ])
  const [saving, setSaving] = useState(false)

  const addStage = () => setStages([...stages, { name: '', color: '#6B7280', is_won: false, is_lost: false }])
  const removeStage = (i: number) => {
    if (stages[i].deal_count) {
      toast.error(`A etapa "${stages[i].name}" tem negócios. Mova-os para outra etapa antes de removê-la.`)
      return
    }
    setStages(stages.filter((_, idx) => idx !== i))
  }
  const moveStage = (i: number, step: number) => {
    const next = [...stages]
    ;[next[i], next[i + step]] = [next[i + step], next[i]]
    setStages(next)
  }

  const handleCreate = async () => {
    if (!name.trim()) { toast.error('Nome é obrigatório'); return }
    if (stages.some(s => !s.name.trim())) { toast.error('Todas as etapas precisam de nome'); return }
    setSaving(true)
    try {
      const payload = stages.map(({ deal_count, ...stage }) => stage)
      if (funnel) {
        await api.put(`/funnels/${funnel.id}`, { name, description: funnel.description || '', stages: payload })
        toast.success('Funil salvo')
      } else {
        await api.post('/funnels', { name, stages: payload })
        toast.success('Funil criado!')
      }
      onCreated()
    } catch (error: any) {
      toast.error(error.response?.data?.error || (funnel ? 'Erro ao salvar' : 'Erro ao criar'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <div className="fixed inset-0 bg-black/50 flex items-center justify-center z-50 p-4">
      <div className="bg-white rounded-2xl p-6 w-full max-w-lg max-h-[90vh] overflow-y-auto">
        <div className="flex items-center justify-between mb-4">
          <h3 className="text-lg font-semibold text-gray-900">{funnel ? 'Editar funil de vendas' : 'Criar funil de vendas'}</h3>
          <button onClick={onClose} className="text-gray-400 hover:text-gray-600"><X size={20} /></button>
        </div>

        <div className="space-y-4">
          <div>
            <label className="block text-sm font-medium text-gray-700 mb-1">Nome do funil</label>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              className="input"
              placeholder="Ex: Vendas B2B, Imóveis, Serviços..."
            />
          </div>

          <div>
            <label className="block text-sm font-medium text-gray-700 mb-2">Etapas</label>
            <div className="space-y-2">
              {stages.map((stage, i) => (
                <div key={i} className="flex items-center gap-2">
                  <input
                    type="color"
                    value={stage.color}
                    onChange={(e) => {
                      const newStages = [...stages]
                      newStages[i] = { ...newStages[i], color: e.target.value }
                      setStages(newStages)
                    }}
                    className="w-8 h-8 rounded border border-gray-200 cursor-pointer"
                  />
                  <input
                    type="text"
                    value={stage.name}
                    onChange={(e) => {
                      const newStages = [...stages]
                      newStages[i] = { ...newStages[i], name: e.target.value }
                      setStages(newStages)
                    }}
                    className="input flex-1"
                    placeholder={`Etapa ${i + 1}`}
                  />
                  <select
                    aria-label={`Tipo da etapa ${i + 1}`}
                    value={stage.is_won ? 'won' : stage.is_lost ? 'lost' : 'open'}
                    onChange={(e) => {
                      const newStages = [...stages]
                      newStages[i] = { ...newStages[i], is_won: e.target.value === 'won', is_lost: e.target.value === 'lost' }
                      setStages(newStages)
                    }}
                    className="input w-32"
                  >
                    <option value="open">Em andamento</option>
                    <option value="won">Ganho</option>
                    <option value="lost">Perda</option>
                  </select>
                  {funnel && (
                    <div className="flex flex-col">
                      <button type="button" disabled={i === 0} onClick={() => moveStage(i, -1)} aria-label={`Subir etapa ${i + 1}`} className="text-xs leading-none text-gray-400 hover:text-gray-700 disabled:opacity-30">▲</button>
                      <button type="button" disabled={i === stages.length - 1} onClick={() => moveStage(i, 1)} aria-label={`Descer etapa ${i + 1}`} className="text-xs leading-none text-gray-400 hover:text-gray-700 disabled:opacity-30">▼</button>
                    </div>
                  )}
                  {stages.length > (funnel ? 1 : 2) && (
                    <button onClick={() => removeStage(i)} aria-label={`Remover etapa ${i + 1}`} className="text-red-400 hover:text-red-600">
                      <X size={16} />
                    </button>
                  )}
                </div>
              ))}
            </div>
            <button onClick={addStage} className="text-xs text-primary-600 mt-2 hover:text-primary-700">
              + Adicionar etapa
            </button>
          </div>
        </div>

        <div className="flex gap-3 mt-6">
          <button onClick={onClose} className="btn-secondary flex-1">Cancelar</button>
          <button onClick={handleCreate} disabled={saving} className="btn-primary flex-1">
            {saving ? (funnel ? 'Salvando...' : 'Criando...') : (funnel ? 'Salvar funil' : 'Criar funil')}
          </button>
        </div>
      </div>
    </div>
  )
}

function DealModal({ deal, onClose, onSaved }: { deal?: Deal; onClose: () => void; onSaved: (data: any) => void }) {
  const [title, setTitle] = useState(deal?.title || '')
  const [value, setValue] = useState(deal?.value ? String(deal.value) : '')
  const [contactSearch, setContactSearch] = useState('')
  const [selectedContact, setSelectedContact] = useState<{id: string; name: string; phone: string} | null>(null)
  const [showContactResults, setShowContactResults] = useState(false)

  const { data: contacts = [] } = useQuery({
    queryKey: ['funnel-deal-contact-search', contactSearch],
    queryFn: async () => {
      const response = await api.get('/contacts', { params: { search: contactSearch, limit: 5 } })
      return ((response.data.contacts || []) as any[]).map((c: any) => ({ id: c.id, name: c.name || c.phone, phone: c.phone })) as Array<{id: string; name: string; phone: string}>
    },
    enabled: contactSearch.length >= 2,
  })

  const searchContacts = (query: string) => {
    setContactSearch(query)
    setShowContactResults(query.length >= 2)
  }

  return (
    <div className="fixed inset-0 bg-black/50 flex items-center justify-center z-50 p-4">
      <div className="bg-white rounded-2xl p-6 w-full max-w-md">
        <div className="flex items-center justify-between mb-4">
          <h3 className="text-lg font-semibold text-gray-900">{deal ? 'Editar oportunidade' : 'Nova oportunidade'}</h3>
          <button onClick={onClose} className="text-gray-400 hover:text-gray-600"><X size={20} /></button>
        </div>

        <div className="space-y-4">
          <div>
            <label className="block text-sm font-medium text-gray-700 mb-1">Título</label>
            <input
              type="text"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              className="input"
              placeholder="Ex: Proposta comercial - João"
            />
          </div>
          <div>
            <label className="block text-sm font-medium text-gray-700 mb-1">Valor (R$)</label>
            <input
              type="number"
              min="0"
              step="0.01"
              value={value}
              onChange={(e) => setValue(e.target.value)}
              className="input"
              placeholder="0,00"
            />
          </div>
          {deal?.contact_name && <p className="text-sm text-gray-500">Contato: {deal.contact_name}</p>}
          {!deal && <div className="relative">
            <label className="block text-sm font-medium text-gray-700 mb-1">Contato</label>
            {selectedContact ? (
              <div className="flex items-center justify-between p-2 bg-green-50 border border-green-200 rounded-lg">
                <div>
                  <p className="text-sm font-medium text-gray-900">{selectedContact.name}</p>
                  <p className="text-xs text-gray-500">{selectedContact.phone}</p>
                </div>
                <button onClick={() => { setSelectedContact(null); setContactSearch('') }} className="text-gray-400 hover:text-red-500">
                  <X size={14} />
                </button>
              </div>
            ) : (
              <>
                <input
                  type="text"
                  value={contactSearch}
                  onChange={(e) => searchContacts(e.target.value)}
                  className="input"
                  placeholder="Buscar contato por nome ou telefone..."
                />
                {showContactResults && contacts.length > 0 && (
                  <div className="absolute z-10 w-full mt-1 bg-white border border-gray-200 rounded-lg shadow-lg max-h-40 overflow-y-auto">
                    {contacts.map((contact) => (
                      <button
                        key={contact.id}
                        onClick={() => {
                          setSelectedContact(contact)
                          setContactSearch('')
                          setShowContactResults(false)
                        }}
                        className="w-full text-left px-3 py-2 hover:bg-gray-50 border-b border-gray-50"
                      >
                        <p className="text-sm font-medium text-gray-900">{contact.name}</p>
                        <p className="text-xs text-gray-400">{contact.phone}</p>
                      </button>
                    ))}
                  </div>
                )}
              </>
            )}
          </div>}
        </div>

        <div className="flex gap-3 mt-6">
          <button onClick={onClose} className="btn-secondary flex-1">Cancelar</button>
          <button
            onClick={() => onSaved({
              title,
              value: parseFloat(value) || 0,
              contact_id: selectedContact?.id || '',
              contact_name: selectedContact?.name || '',
            })}
            disabled={!title.trim()}
            className="btn-primary flex-1"
          >
            {deal ? 'Salvar' : 'Criar'}
          </button>
        </div>
      </div>
    </div>
  )
}
