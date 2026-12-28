export const announcementImageTypes = ['image/png', 'image/jpeg', 'image/webp', 'image/gif']
export const maxAnnouncementImageSizeMiB = 5

const imageExtension = /\.(png|jpe?g|webp|gif)$/i

export function isUploadedAnnouncementImageURL(value: unknown): value is string {
  return typeof value === 'string' && /^\/api\/v1\/announcements\/images\/[0-9a-f]{64}\.(png|jpg|webp|gif)$/.test(value)
}

export function validateAnnouncementImage(file: File) {
  if (file.type && file.type !== 'application/octet-stream') {
    if (!announcementImageTypes.includes(file.type)) return 'invalidImageType'
  } else if (!imageExtension.test(file.name)) {
    return 'invalidImageType'
  }
  if (file.size === 0) return 'invalidImage'
  if (file.size > maxAnnouncementImageSizeMiB * 1024 * 1024) return 'imageTooLarge'
  return ''
}

export function announcementImageUploadError(error: unknown) {
  const status = error && typeof error === 'object' && 'status' in error ? error.status : undefined
  if (status === 413) return 'imageTooLarge'
  if (status === 415) return 'invalidImageType'
  if (status === 400) return 'invalidImage'
  return 'uploadFailed'
}
