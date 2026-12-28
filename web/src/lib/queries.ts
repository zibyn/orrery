import {
  api,
  listAll,
  type CapacityNode,
  type ListResponse,
  type Sandbox,
  type Template,
  type TemplateVersion,
  type Volume,
} from '@/api'

export const capacityQuery = {
  queryKey: ['capacity'],
  queryFn: () => api<ListResponse<CapacityNode>>('GET', '/capacity'),
}

export const templatesQuery = {
  queryKey: ['templates'],
  queryFn: () => listAll<Template>('/templates'),
}

export const volumesQuery = {
  queryKey: ['volumes'],
  queryFn: () => listAll<Volume>('/volumes'),
}

export function sandboxQuery(id: string) {
  return {
    queryKey: ['sandbox', id],
    queryFn: () => api<Sandbox>('GET', `/sandboxes/${id}`),
  }
}

export function templateQuery(id: string) {
  return {
    queryKey: ['template', id],
    queryFn: () => api<Template>('GET', `/templates/${id}`),
  }
}

export function templateVersionQuery(id: string, version: string | undefined) {
  return {
    queryKey: ['template-version', id, version],
    queryFn: () => api<TemplateVersion>('GET', `/templates/${id}/versions/${version}`),
  }
}
