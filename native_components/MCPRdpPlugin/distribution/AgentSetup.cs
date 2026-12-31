// Compiled by build_agent_setup.py. Only the agent side of the verified kit is embedded.
using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Drawing;
using System.IO;
using System.Reflection;
using System.Runtime.InteropServices;
using System.Runtime.Serialization;
using System.Runtime.Serialization.Json;
using System.Security.Cryptography;
using System.Threading;
using System.Windows.Forms;

internal static class AgentSetup
{
    const string Release = "@@RELEASE@@", Suffix = "@@SUFFIX@@";
    static readonly bool SupportsPairing = "@@PAIR@@" == "yes";
    static readonly bool SupportsUpgrade = "@@UPGRADE@@" == "yes";
    static readonly string Title = "Toolkit RDP" + Suffix;
    static readonly Dictionary<string, string> Files = new Dictionary<string, string> {
        { "toolkit-agent.exe", "@@AGENT@@" }, { "Setup.ps1", "@@SETUP@@" },
        { "Service-Agent.ps1", "@@SERVICE@@" }
    };
    static AgentSetup()
    {
        if (!String.IsNullOrEmpty("@@EPF@@")) Files.Add("@@EPF_NAME@@", "@@EPF@@");
    }
    [StructLayout(LayoutKind.Sequential, CharSet=CharSet.Unicode)]
    struct VersionInfo {
        public int Size, Major, Minor, Build, Platform;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst=128)] public string ServicePack;
    }
    [DllImport("ntdll.dll")] static extern int RtlGetVersion(ref VersionInfo info);
    [DllImport("kernel32.dll")] static extern void GetNativeSystemInfo(IntPtr info);

    internal static void RequireSystem(int major, int arch)
    {
        if (major < 10 || arch != 9 || !Environment.Is64BitProcess)
            throw new InvalidOperationException("Агент требует Windows 10 или Windows Server 2016 и новее, x64. На Windows Server 2012 R2 продолжайте работу с обработкой Toolkit без агента.");
    }
    internal static void Verify(Stream stream, string expected)
    {
        using (var sha = SHA256.Create()) {
            if (stream == null || !String.Equals(BitConverter.ToString(sha.ComputeHash(stream)).Replace("-", ""),
                                                   expected, StringComparison.OrdinalIgnoreCase))
                throw new InvalidDataException("Пакет повреждён. Загрузите проверенный установщик заново.");
            stream.Position = 0;
        }
    }
    static Stream Resource(string name)
    {
        return Assembly.GetExecutingAssembly().GetManifestResourceStream(name);
    }
    internal static string ChooseAction(bool existing, bool remove, bool confirmed)
    {
        if (!confirmed || (remove && !existing)) return null;
        return remove ? "Remove" : existing ? "Repair" : "Install";
    }
    internal static string Preflight()
    {
        VersionInfo v = new VersionInfo();
        v.Size = Marshal.SizeOf(v);
        if (RtlGetVersion(ref v) != 0) throw new InvalidOperationException("Не удалось определить версию Windows.");
        IntPtr system = Marshal.AllocHGlobal(128);
        try {
            GetNativeSystemInfo(system);
            RequireSystem(v.Major, Marshal.ReadInt16(system));
        } finally { Marshal.FreeHGlobal(system); }
        string ps = Path.Combine(Environment.SystemDirectory, @"WindowsPowerShell\v1.0\powershell.exe");
        if (!File.Exists(ps)) throw new InvalidOperationException("Для установки нужен Windows PowerShell 5.1.");
        foreach (var item in Files)
            using (var data = Resource(item.Key)) Verify(data, item.Value);
        return ps;
    }
    // Only public identities and old policy are needed here. The agent
    // validates the actual pair, local policy and outstanding operations.
    [DataContract]
    sealed class PairFields
    {
        [DataMember(Name="certificate")] public string Certificate { get; set; }
        [DataMember(Name="confirmed_pair_v1")] public string Confirmed { get; set; }
    }
    internal sealed class PairSnapshot
    {
        internal readonly string Peer, Terminal, Policy, Label;
        internal readonly bool Confirmed;

        static string Hash(byte[] bytes)
        {
            using (var sha = SHA256.Create())
                return BitConverter.ToString(sha.ComputeHash(bytes)).Replace("-", "").ToLowerInvariant();
        }
        static PairFields Read(string path, out string hash)
        {
            if ((File.GetAttributes(path) & FileAttributes.ReparsePoint) != 0)
                throw new InvalidDataException("Проверьте файлы привязки.");
            using (var input = File.Open(path, FileMode.Open, FileAccess.Read, FileShare.Read)) {
                if (input.Length == 0 || input.Length > 16384) throw new InvalidDataException("Проверьте файлы привязки.");
                byte[] data = new BinaryReader(input).ReadBytes((int)input.Length);
                if (data.Length != input.Length) throw new EndOfStreamException();
                hash = Hash(data);
                int skip = data.Length >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf ? 3 : 0;
                using (var json = new MemoryStream(data, skip, data.Length - skip))
                    return (PairFields)new DataContractJsonSerializer(typeof(PairFields)).ReadObject(json);
            }
        }
        static string PublicFingerprint(string path)
        {
            // The first PEM block is the public certificate. Stop at its end.
            const string end = "-----END CERTIFICATE-----";
            if ((File.GetAttributes(path) & FileAttributes.ReparsePoint) != 0)
                throw new InvalidDataException("Проверьте сертификат терминала.");
            using (var input = new FileStream(path, FileMode.Open, FileAccess.Read, FileShare.Read, 1)) {
                var line = new System.Text.StringBuilder();
                var body = new System.Text.StringBuilder();
                bool header = true;
                for (int n = 0; n < 8192; n++) {
                    int b = input.ReadByte();
                    if (b == -1 || b > 127) break;
                    if (b == '\r') continue;
                    if (b != '\n') { line.Append((char)b); continue; }
                    string data = line.ToString();
                    line.Clear();
                    if (header) {
                        if (data != "-----BEGIN CERTIFICATE-----") break;
                        header = false;
                    } else if (data == end && body.Length > 0) {
                        return Hash(Convert.FromBase64String(body.ToString()));
                    } else if (data.StartsWith("-")) break;
                    else body.Append(data);
                }
            }
            throw new InvalidDataException("Проверьте сертификат терминала.");
        }

        internal PairSnapshot(string profile)
        {
            if ((File.GetAttributes(profile) & FileAttributes.ReparsePoint) != 0)
                throw new InvalidDataException("Проверьте папку привязки.");
            var saved = Read(Path.Combine(profile, "peer-pc.json"), out Peer);
            if (saved == null || String.IsNullOrEmpty(saved.Certificate)) throw new InvalidDataException("Проверьте привязку ПК.");
            Label = Hash(Convert.FromBase64String(saved.Certificate)).Substring(0, 12);
            Terminal = PublicFingerprint(Path.Combine(profile, "identity.pem"));
            try {
                var policy = Read(Path.Combine(profile, "policy.json"), out Policy);
                if (policy == null) throw new InvalidDataException("Проверьте настройки агента.");
                Confirmed = !String.IsNullOrEmpty(policy.Confirmed);
            } catch (FileNotFoundException) { Policy = "absent"; }
        }
    }

    internal static PairSnapshot InspectPair(string profile, bool linked, bool pending)
    {
        if (!SupportsUpgrade || !linked || pending) return null;
        return new PairSnapshot(profile);
    }

    internal static void Service(string local, string powershell, string action, bool startup, bool linked, bool pending,
                                 PairSnapshot pair = null, bool upgrade = false)
    {
        if (upgrade && (!SupportsUpgrade || pair == null || pair.Confirmed || !linked || pending || action == "Remove"))
            throw new InvalidOperationException("Переход для этой привязки недоступен.");
        var folder = Path.Combine(local, "Toolkit-Agent-Setup-" + Guid.NewGuid().ToString("N"));
        if (Directory.Exists(folder) || (File.GetAttributes(local) & FileAttributes.ReparsePoint) != 0)
            throw new InvalidOperationException("Не удалось подтвердить локальную папку пользователя.");
        var payload = Path.Combine(folder, "Agent");
        Directory.CreateDirectory(payload);
        var locks = new List<FileStream>();
        var created = new List<string>();
        try {
            foreach (var item in Files) {
                var path = Path.Combine(payload, item.Key);
                using (var dst = new FileStream(path, FileMode.CreateNew, FileAccess.Write, FileShare.None))
                using (var src = Resource(item.Key)) {
                    created.Add(path);
                    src.CopyTo(dst);
                }
                var handle = File.Open(path, FileMode.Open, FileAccess.Read, FileShare.Read);
                locks.Add(handle);
                Verify(handle, item.Value);
            }
            var args = "-NoLogo -NoProfile -NonInteractive -File \"" + Path.Combine(payload, "Service-Agent.ps1")
                       + "\" -Action " + action + (startup ? " -Startup" : "") + (linked ? " -Linked" : "")
                       + (pending ? " -Pending" : "")
                       + (pair == null ? "" : " -SeenPeer " + pair.Peer + " -SeenPolicy " + pair.Policy)
                       + (upgrade ? " -Upgrade -SeenTerminal " + pair.Terminal : "");
#if SETUP_STAND
            // Compiled only into the automated tests with an inert fixture.
            args += " -Stand -TestProfile \"" + local + "\"";
#endif
            var start = new ProcessStartInfo(powershell, args) {
                UseShellExecute = false, WorkingDirectory = payload, CreateNoWindow = true
            };
            start.EnvironmentVariables["PSModulePath"] = Path.Combine(Path.GetDirectoryName(powershell), "Modules");
            using (var process = Process.Start(start)) {
                process.WaitForExit();
                switch (process.ExitCode) {
                case 0: return;
                case 10: throw new InvalidOperationException("Закройте агент через значок у часов. Затем повторите действие.");
                case 11: throw new InvalidOperationException("Проверьте незавершённые задания, доступ к папке и ярлык автозапуска. Если файл занят, закройте его.");
                case 12: throw new InvalidOperationException("Не удалось полностью вернуть предыдущую версию. Проверьте автозагрузку и повторите восстановление с прежним комплектом.");
                case 13: throw new InvalidOperationException("Остались правила доступа прежней пары. Мастер сохранил их. Новая привязка недоступна. Не удаляйте настройки вручную.");
                case 14: throw new InvalidOperationException("Привязка или права изменились. Заново откройте мастер и проверьте данные ПК.");
                case 15: throw new InvalidOperationException("Агент отклонил переход. Проверьте прежнюю привязку, настройки доступа и незавершённые задания.");
                case 16: throw new InvalidOperationException("Не удалось подтвердить возврат прежних прав. Не запускайте агент. Проверьте привязку, настройки доступа и автозапуск.");
                default: throw new InvalidOperationException("Установка не завершилась. Проверьте доступ к папке и разрешение на запуск сценариев Windows PowerShell 5.1.");
                }
            }
        } finally {
            foreach (var handle in locks) handle.Dispose();
            foreach (var path in created) File.Delete(path);
            Directory.Delete(payload, false);
            Directory.Delete(folder, false);
        }
    }

    internal static void ShowWizard(string ps, string local, string startup, Action<Form> showDialog)
    {
        if (String.IsNullOrEmpty(local) || String.IsNullOrEmpty(startup))
            throw new InvalidOperationException("Папки профиля Windows недоступны.");
        var root = Path.Combine(local, "1C-MCP-Toolkit", "RDP" + Suffix, "Agent");
        var profile = Path.Combine(local, "1C-MCP-Toolkit-RDP-Agent" + Suffix);
        bool installed = Directory.Exists(Path.Combine(root, Release));
        bool removable = File.Exists(Path.Combine(root, Release, "toolkit-agent.exe"));
        bool previous = Directory.Exists(root) && Directory.GetDirectories(root).Length > 0;
        bool linked = File.Exists(Path.Combine(profile, "peer-pc.json"));
        bool pending = File.Exists(Path.Combine(profile, "pending-pair.json"));
        PairSnapshot current = InspectPair(profile, linked, pending);
        bool offerUpgrade = current != null && !current.Confirmed;
        bool oldPolicy = SupportsPairing && !pending && !linked && File.Exists(Path.Combine(profile, "policy.json"));
        if (pending && !SupportsPairing)
            throw new InvalidOperationException("Осталось неподтверждённое подключение. Откройте мастер той версии, которая создала приглашение.");
        string primary = installed ? "Восстановить" : previous ? "Обновить" : "Установить";
        using (var form = new Form {
            Text = Title, ClientSize = new Size(604, 413 + (offerUpgrade ? 40 : 0)), StartPosition = FormStartPosition.CenterScreen,
            FormBorderStyle = FormBorderStyle.FixedDialog, MaximizeBox = false, MinimizeBox = false,
            AutoScaleDimensions = new SizeF(96,96), AutoScaleMode = AutoScaleMode.Dpi,
            Font = new Font("Segoe UI", 10), BackColor = Color.White
        }) {
            var title = new Label { Text = "Агент сеанса RDP", AutoSize = true, Left = 24, Top = 18,
                Font = new Font("Segoe UI", 16, FontStyle.Bold) };
            var text = new Label { Left = 26, Top = 65, Width = 550, Height = 180,
                Text = "Версия " + Release + ". Установка только для вашего профиля Windows.\n\n" +
                       "После привязки доверенный ПК сможет обмениваться файлами в выделенных папках, запускать 1С, зарегистрированные задания и приложения, управлять своими запусками и делать снимки всего рабочего стола RDP.\n\n" +
                       (oldPolicy ? "Остались правила прежней пары. Новая привязка пока недоступна. Сохраните настройки." :
                        pending ? "Агент сверит ранее начатое подключение с GoProxy." :
                        offerUpgrade ? "По умолчанию права сохранятся. Для перехода на полный набор сначала подтвердите его в GoProxy на ПК." :
                        linked ? "Прежняя привязка и её права сохранятся." : SupportsPairing ?
                         "Агент покажет код. Введите его на своём ПК в разделе «Каналы» GoProxy." :
                         "Этот выпуск не поддерживает код. Для новой привязки выберите более новый комплект.") };
            var auto = new CheckBox { Left = 26, Top = 242, AutoSize = true,
                Checked = File.Exists(Path.Combine(startup, "1C MCP Toolkit Agent" + Suffix + ".lnk")),
                Text = "Запускать агент при входе в Windows" };
            int shift = offerUpgrade ? 40 : 0;
            var upgrade = new CheckBox { Left = 26, Top = 277, AutoSize = true, Visible = offerUpgrade,
                Text = "Перейти на полный набор функций для ПК " + (offerUpgrade ? current.Label : "") };
            var agree = new CheckBox { Left = 26, Top = 277 + shift, AutoSize = true,
                Text = linked && !pending ? "Согласен запустить агент с прежними правами" :
                    "Согласен предоставить указанный доступ после привязки" };
            upgrade.CheckedChanged += delegate {
                agree.Checked = false;
                agree.Text = upgrade.Checked ? "Согласен предоставить этому ПК весь указанный доступ" :
                    "Согласен запустить агент с прежними правами";
            };
            var apply = new Button { Text = primary, Enabled = false, Left = 267, Top = 346 + shift, Width = 166, Height = 40 };
            var cancel = new Button { Text = "Отмена", Left = 443, Top = 346 + shift, Width = 134, Height = 40, DialogResult = DialogResult.Cancel };
            var remove = new Button { Text = "Удалить", Visible = removable, Left = 26, Top = 346 + shift, Width = 128, Height = 40 };
            var status = new Label { Left = 26, Top = 312 + shift, Width = 550, Height = 29 };
            if (oldPolicy) {
                auto.Enabled = false;
                agree.Enabled = false;
                status.Text = "Мастер не может перенести прежние права на новое подключение.";
            }
            agree.CheckedChanged += delegate { apply.Enabled = agree.Checked; };
            bool busy = false;
            form.FormClosing += delegate(object sender, FormClosingEventArgs e) { if (busy) e.Cancel = true; };
            EventHandler run = async delegate(object sender, EventArgs e) {
                bool uninstall = sender == remove;
                if (busy) return;
                bool confirmed = uninstall ? MessageBox.Show(form, "Удалить эту версию, отключить её автозапуск и отозвать доверие к ПК? Журнал и пользовательские файлы сохранятся.",
                    Title, MessageBoxButtons.YesNo, MessageBoxIcon.Warning, MessageBoxDefaultButton.Button2) == DialogResult.Yes : agree.Checked;
                string action = ChooseAction(installed, uninstall, confirmed);
                if (action == null) return;
                bool promote = !uninstall && offerUpgrade && upgrade.Checked;
                if (promote && MessageBox.Show(form,
                    "Предоставить ПК " + current.Label + " весь указанный доступ, включая снимки рабочего стола?\n\n" +
                    "Агент создаст новые папки обмена. Прежние файлы останутся на месте. До подтверждения на ПК связь будет недоступна.",
                    Title, MessageBoxButtons.YesNo, MessageBoxIcon.Warning, MessageBoxDefaultButton.Button2) != DialogResult.Yes)
                    return;
                busy = true;
                form.Enabled = false;
                status.Text = "Проверяем комплект и профиль. Дождитесь завершения.";
                bool requestedStartup = !uninstall && auto.Checked;
                try {
                    await System.Threading.Tasks.Task.Run(delegate {
                        Service(local, ps, action, requestedStartup, linked, pending, current, promote);
                    });
                    status.Text = uninstall ? "Агент удалён." : "Установка завершена.";
                    MessageBox.Show(form, uninstall ? "Агент удалён. Журнал сохранён." :
                        promote ? "Терминал подтвердил переход. Проверьте связь в GoProxy. Чтобы соединение работало, обе стороны должны подтвердить переход." :
                        linked || pending ? "Агент запущен. Проверьте связь через значок Toolkit RDP у часов." :
                        SupportsPairing ? "Подтвердите код агента на своём ПК в GoProxy." :
                        "Установка завершена. Эта версия не поддерживает привязку по коду.", Title);
                } catch (Exception ex) {
                    MessageBox.Show(form, ex is InvalidOperationException ? ex.Message : "Проверьте доступ к файлам и повторите установку.", Title, MessageBoxButtons.OK, MessageBoxIcon.Error);
                } finally {
                    busy = false;
                    form.Close();
                }
            };
            apply.Click += run;
            remove.Click += run;
            form.CancelButton = cancel;
            form.Controls.AddRange(new Control[] { title, text, auto, upgrade, agree, status, apply, cancel, remove });
            showDialog(form);
        }
    }

    [STAThread]
    static void Main()
    {
        Application.EnableVisualStyles();
        try {
            string ps = Preflight();
            bool owner;
            using (var guard = new Mutex(true, @"Local\ToolkitRdpSetupWizard" + Suffix, out owner)) {
                if (!owner) throw new InvalidOperationException("Установщик уже открыт.");
                ShowWizard(ps, Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData),
                           Environment.GetFolderPath(Environment.SpecialFolder.Startup),
                           form => form.ShowDialog());
            }
        } catch (Exception ex) {
            MessageBox.Show(ex is InvalidOperationException || ex is InvalidDataException ? ex.Message :
                "Не удалось проверить систему или комплект.", Title, MessageBoxButtons.OK, MessageBoxIcon.Error);
        }
    }
}
