package mtplugin

// 官方镜像是 distroless，没有 /usr/share/zoneinfo；嵌入时区数据库后插件在任何环境下都能
// time.LoadLocation("America/New_York") 等（约增加 450KB）。
import _ "time/tzdata"
