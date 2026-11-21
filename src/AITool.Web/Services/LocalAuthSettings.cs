using System.Security.Cryptography;
using System.Text;
using System.Text.Json;

namespace AITool.Web.Services;

/// <summary>Deployment-local auth material. Never write secrets into distributable appsettings.json.</summary>
public sealed class LocalAuthSettings(IConfiguration configuration, IHostEnvironment environment)
{
    // Fingerprints of compromised historical defaults, not the credentials themselves.
    internal const string PublishedSigningKeyHash = "D6DCE5C94CE3624B62C44088605FD9A328B4D502A964FCEA64EEBDABCD20700D";
    internal const string PublishedPasswordHashHash = "4EA27369A05BE38CF475000B83A20671D39BA6AD0EC04AC86976FED748E6C554";
    private static readonly object Gate = new();
    private string? _testingPasswordHash;
    private string? _testingBootstrapToken;
    private readonly string _path = Path.GetFullPath(configuration["AuthSecurity:LocalSettingsPath"] ?? ".aitool-auth.json", environment.ContentRootPath);
    private string? _testingSigningKey;

    internal static bool MatchesPublished(string? value, string fingerprint) => !string.IsNullOrWhiteSpace(value)
        && Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes(value))).Equals(fingerprint, StringComparison.Ordinal);

    public string ResolveSigningKey()
    {
        var configured = configuration["Jwt:SigningKey"];
        if (!string.IsNullOrWhiteSpace(configured) && !MatchesPublished(configured, PublishedSigningKeyHash))
        {
            if (Encoding.UTF8.GetByteCount(configured) < 32) throw new InvalidOperationException("Jwt:SigningKey must contain at least 32 UTF-8 bytes.");
            return configured;
        }
        if (environment.IsEnvironment("Testing")) return _testingSigningKey ??= Convert.ToBase64String(RandomNumberGenerator.GetBytes(48));
        lock (Gate)
        {
            using var lease = LockFile();
            var data = Read();
            if (string.IsNullOrWhiteSpace(data.SigningKey) || MatchesPublished(data.SigningKey, PublishedSigningKeyHash))
            {
                data.SigningKey = Convert.ToBase64String(RandomNumberGenerator.GetBytes(48));
                Save(data);
            }
            if (Encoding.UTF8.GetByteCount(data.SigningKey) < 32) throw new InvalidOperationException("Local authentication signing key is invalid; restore the protected local settings file.");
            return data.SigningKey;
        }
    }

    internal bool HasConfiguredPasswordHash => !string.IsNullOrWhiteSpace(configuration["AdminAuth:PasswordHash"]);

    public string GetPasswordHash()
    {
        var configured = configuration["AdminAuth:PasswordHash"]?.Trim();
        var local = environment.IsEnvironment("Testing") ? _testingPasswordHash : Read().PasswordHash;
        var hash = !string.IsNullOrWhiteSpace(configured) ? configured : local;
        if (MatchesPublished(hash, PublishedPasswordHashHash))
            throw new InvalidOperationException("The historical distributed admin password hash is compromised. Set a new AdminAuth:PasswordHash through secure deployment configuration before starting; remote password reset is not enabled automatically.");
        return hash ?? string.Empty;
    }

    internal void SavePasswordHash(string hash)
    {
        if (environment.IsEnvironment("Testing")) { _testingPasswordHash = hash; return; }
        lock (Gate)
        {
            using var lease = LockFile();
            var data = Read();
            data.PasswordHash = hash;
            Save(data);
        }
    }

    internal string GetBootstrapToken()
    {
        var configured = configuration["AuthSecurity:BootstrapToken"];
        if (!string.IsNullOrWhiteSpace(configured))
        {
            if (configured.Length is < 32 or > 1024) throw new InvalidOperationException("AuthSecurity:BootstrapToken must be a random token of at least 32 characters.");
            return configured;
        }
        if (environment.IsEnvironment("Testing")) return _testingBootstrapToken ??= Convert.ToHexString(RandomNumberGenerator.GetBytes(32));
        lock (Gate)
        {
            using var lease = LockFile();
            var data = Read();
            if (string.IsNullOrWhiteSpace(data.BootstrapToken))
            {
                data.BootstrapToken = Convert.ToHexString(RandomNumberGenerator.GetBytes(32));
                Save(data);
            }
            return data.BootstrapToken;
        }
    }

    public bool IsBootstrapTokenValid(string? candidate)
    {
        if (string.IsNullOrWhiteSpace(candidate) || candidate.Length > 1024) return false;
        var expected = SHA256.HashData(Encoding.UTF8.GetBytes(GetBootstrapToken()));
        var actual = SHA256.HashData(Encoding.UTF8.GetBytes(candidate));
        return CryptographicOperations.FixedTimeEquals(expected, actual);
    }

    public bool TrySetInitialPassword(string password)
    {
        lock (Gate)
        {
            if (environment.IsEnvironment("Testing"))
            {
                if (!string.IsNullOrWhiteSpace(GetPasswordHash())) return false;
                _testingPasswordHash = PasswordHasher.Hash(password);
                return true;
            }
            using var lease = LockFile();
            if (!string.IsNullOrWhiteSpace(GetPasswordHash())) return false;
            var data = Read();
            data.PasswordHash = PasswordHasher.Hash(password);
            data.BootstrapToken = string.Empty;
            Save(data);
            return true;
        }
    }

    private FileStream LockFile()
    {
        Directory.CreateDirectory(Path.GetDirectoryName(_path)!);
        for (var attempt = 0; ; attempt++)
        {
            try
            {
                var file = new FileStream(_path + ".lock", FileMode.OpenOrCreate, FileAccess.ReadWrite, FileShare.None);
                Secure(_path + ".lock");
                return file;
            }
            catch (IOException) when (attempt < 100) { Thread.Sleep(25); }
        }
    }

    private AuthFile Read()
    {
        if (!File.Exists(_path)) return new();
        Secure(_path);
        // Fail closed on damage: never replace an unreadable secret file with new credentials.
        try { return JsonSerializer.Deserialize<AuthFile>(File.ReadAllText(_path)) ?? throw new JsonException(); }
        catch (Exception ex) when (ex is JsonException or IOException)
        { throw new InvalidOperationException("Local authentication settings could not be read. Restore the file from a secure backup."); }
    }

    private void Save(AuthFile data)
    {
        var temp = _path + "." + Guid.NewGuid().ToString("N") + ".tmp";
        try
        {
            var options = new FileStreamOptions { Mode = FileMode.CreateNew, Access = FileAccess.Write };
            if (!OperatingSystem.IsWindows()) options.UnixCreateMode = UnixFileMode.UserRead | UnixFileMode.UserWrite;
            using (var stream = new FileStream(temp, options))
            {
                JsonSerializer.Serialize(stream, data);
                stream.Flush(flushToDisk: true);
            }
            File.Move(temp, _path, overwrite: true);
            Secure(_path);
        }
        finally { if (File.Exists(temp)) File.Delete(temp); }
    }

    private static void Secure(string path)
    {
        if (!OperatingSystem.IsWindows()) File.SetUnixFileMode(path, UnixFileMode.UserRead | UnixFileMode.UserWrite);
    }

    private sealed class AuthFile
    {
        public string SigningKey { get; set; } = string.Empty;
        public string PasswordHash { get; set; } = string.Empty;
        public string BootstrapToken { get; set; } = string.Empty;
    }
}
