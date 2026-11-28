export default {
  pricingTitle: 'DeepSeek 工具定价',
  pricingHint: '留空使用下一层适用价格，填 0 表示免费。分组中精确匹配工具的价格卡优先；Fetch 没有自己的适用价格时继承 Search。',
  independent: '工具使用独立倍率',
  multiplier: '工具倍率',
  billingMode: '按工具用量',
  guideTitle: 'DeepSeek 工具接口',
  access: '使用入口分组为 DeepSeek 的本站密钥，在请求头中传入 Authorization: Bearer API_KEY。不需要 model 或 messages。价格见模型广场，实际扣费见使用记录。',
  price: { search: 'Search 每千次调用', fetch: 'Fetch 每千次调用', ocr: 'OCR 每千页', asr: 'ASR 每小时音频', tts: 'TTS 每百万计费字符' },
  quantity: { search: '次', fetch: '次', ocr: '页', asr: '小时音频', tts: '百万计费字符' },
  guide: {
    search: '发送含 query 的 JSON。成功返回且 results 非空，计一次调用。',
    fetch: '发送含 url 的 JSON。成功返回且 content 非空，计一次调用。',
    ocr: '使用 multipart/form-data 上传 file，并将 purpose 设为 text_recognition 或 rich_layout_recognition。按成功识别的 page_count 页计费。',
    asr: '使用 multipart/form-data 的 file 字段上传音频。按音频时长计费，不足一秒向上取整。',
    tts: '发送含 text、voice_id 的 JSON，响应为音频。每个汉字计两个字符，其他字符各计一个。',
  },
}
