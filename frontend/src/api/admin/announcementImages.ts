import { apiClient } from '../client'
import { isUploadedAnnouncementImageURL } from '@/utils/announcementContent'

export async function uploadAnnouncementImage(file: File, signal: AbortSignal): Promise<string> {
  const form = new FormData()
  form.append('file', file)
  const { data } = await apiClient.post<{ url: string }>('/admin/announcements/images', form, {
    headers: { 'Content-Type': 'multipart/form-data' },
    signal
  })
  if (!isUploadedAnnouncementImageURL(data?.url)) {
    throw new Error('Invalid announcement image URL')
  }
  return data.url
}
