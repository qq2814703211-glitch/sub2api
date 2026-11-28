export default {
  pricingTitle: 'DeepSeek tool pricing',
  pricingHint: 'Leave a field blank to use the next applicable rate; enter 0 for free. An exact group tool price card takes precedence. Fetch falls back to Search if it has no applicable rate of its own.',
  independent: 'Use a separate multiplier for tools',
  multiplier: 'Tool multiplier',
  billingMode: 'Tool usage',
  guideTitle: 'DeepSeek tool endpoints',
  access: 'Use a key from a DeepSeek entry group. Send Authorization: Bearer API_KEY to the same site. No model or messages field is needed. Check Model Plaza for rates and Usage for recorded charges.',
  price: { search: 'Search per 1,000 calls', fetch: 'Fetch per 1,000 calls', ocr: 'OCR per 1,000 pages', asr: 'ASR per audio hour', tts: 'TTS per million billable characters' },
  quantity: { search: 'calls', fetch: 'calls', ocr: 'pages', asr: 'audio hours', tts: 'million billable characters' },
  guide: {
    search: 'Send JSON with query. A successful, nonempty results array counts as one call.',
    fetch: 'Send JSON with url. A successful response with nonempty content counts as one call.',
    ocr: 'Send multipart/form-data with file and purpose=text_recognition or rich_layout_recognition. Billing uses the successfully recognized page_count.',
    asr: 'Upload the audio file in the file field of a multipart/form-data request. Billing uses audio duration rounded up to the next second.',
    tts: 'Send JSON with text and voice_id to receive audio. Each Han character counts as two billable characters; other characters count as one.',
  },
}
