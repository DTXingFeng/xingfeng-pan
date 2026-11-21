import { ElMessage } from 'element-plus'
import http from './request.js'
import { createUploader } from './uploads.js'

let storage
try { storage = window.sessionStorage } catch { /* Storage can be disabled. */ }

export const uploader = createUploader(http, ElMessage, storage)
