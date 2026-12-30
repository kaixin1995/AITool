import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { resolve } from 'path'

// 后端地址：默认 15029（生产同进程时走相对路径无需配置），开发时可用 VITE_API_TARGET 覆盖。
const apiTarget = process.env.VITE_API_TARGET || 'http://127.0.0.1:15029'

// 同进程托管：build 产物直接输出到后端 wwwroot，由 ASP.NET Core 提供静态文件服务。
// 开发模式下通过 proxy 把 /api 和 /v1 转发到后端，避免跨域。
export default defineConfig({
  plugins: [vue()],
  // 绝对 base：多级路由（如 /system/settings）下相对路径 ./assets 会解析到错误目录，
  // 导致 JS 加载失败整页白屏。用绝对 / 确保资源路径与路由深度无关。
  base: '/',
  define: {
    // 注入版本号常量，供前端展示。默认 1.0.1（与后端大致对齐，正式发布时由 CI 覆盖）。
    __APP_VERSION__: JSON.stringify(process.env.npm_package_version ?? '1.0.0')
  },
  resolve: {
    alias: {
      '@': resolve(__dirname, 'src')
    }
  },
  build: {
    outDir: '../go/wwwroot',
    emptyOutDir: true,
    sourcemap: false,
    chunkSizeWarningLimit: 1200,
    rollupOptions: {
      output: {
        // 将高频共享的三方依赖合并为稳定 vendor chunk，减少高延迟网络下切页时
        // 14~32 个零散小文件的多轮瀑布请求，同时保持 echarts / markdown 仅按需加载。
        manualChunks(id) {
          if (!id.includes('node_modules')) return undefined
          const norm = id.replace(/\\/g, '/')
          if (norm.includes('/node_modules/echarts/') || norm.includes('/node_modules/zrender/')) {
            return 'vendor-echarts'
          }
          if (
            norm.includes('/node_modules/highlight.js/') ||
            norm.includes('/node_modules/marked/') ||
            norm.includes('/node_modules/xss/')
          ) {
            return 'vendor-markdown'
          }
          if (
            norm.includes('/node_modules/naive-ui/') ||
            norm.includes('/node_modules/vueuc/') ||
            norm.includes('/node_modules/seemly/') ||
            norm.includes('/node_modules/vooks/') ||
            norm.includes('/node_modules/vdirs/') ||
            norm.includes('/node_modules/evtd/') ||
            norm.includes('/node_modules/treemate/') ||
            norm.includes('/node_modules/css-render/') ||
            norm.includes('/node_modules/@css-render/') ||
            norm.includes('/node_modules/date-fns/') ||
            norm.includes('/node_modules/async-validator/') ||
            norm.includes('/node_modules/lodash-es/')
          ) {
            return 'vendor-naive'
          }
          if (
            norm.includes('/node_modules/vue/') ||
            norm.includes('/node_modules/@vue/') ||
            norm.includes('/node_modules/vue-router/') ||
            norm.includes('/node_modules/pinia/') ||
            norm.includes('/node_modules/axios/')
          ) {
            return 'vendor-vue'
          }
          return undefined
        }
      }
    }
  },
  server: {
    port: 5173,
    proxy: {
      '/api': {
        target: apiTarget,
        changeOrigin: true
      },
      '/v1': {
        target: apiTarget,
        changeOrigin: true
      },
      '/health': {
        target: apiTarget,
        changeOrigin: true
      }
    }
  }
})
