// 一次性 .NET 导出脚本（本地运行，勿入部署机）：
//   dotnet script 本文件不可行时，拷入 .NET 解决方案目录新建控制台工程引用
//   Microsoft.AspNetCore.DataProtection 后执行。输出 dotnet-export.json 后：
//   aitool-migrate import-secrets --db aitool.db --key .aitool-master.key --export dotnet-export.json
//
// using Microsoft.AspNetCore.DataProtection;
// using System.Text.Json;
// var folder = "<部署机数据库目录>/.aitool-secrets/<db文件名>";
// var dp = DataProtectionProvider.Create(folder).CreateProtector("AITool.NetworkSecurity.v1");
// record P(string Id, string? Username, string? Password, string? LegacyConfiguration);
// var pkg = new {
//   proxyProfiles = db.Query<...ProxyProfiles...>().Select(r => new P(r.Id,
//       r.ProtectedUsername is null ? null : dp.Unprotect(r.ProtectedUsername),
//       r.ProtectedPassword is null ? null : dp.Unprotect(r.ProtectedPassword),
//       r.ProtectedLegacyConfiguration is null ? null : dp.Unprotect(r.ProtectedLegacyConfiguration))),
//   sessionIsolationKeys = v1Keys.Select(k => new { id = k.Id, plainBase64 = dp.Unprotect(k.ProtectedKey) })
// };
// File.WriteAllText("dotnet-export.json", JsonSerializer.Serialize(pkg));
