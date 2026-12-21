; Velox Download Manager — Windows per-user installer (Inno Setup 6)
; Builds Velox-Setup-<version>.exe into dist\
;
; Build on Windows:
;   ISCC.exe /DAppVersion=1.0.3 installer\velox.iss

#ifndef AppVersion
  #define AppVersion "1.0.3"
#endif

#define AppName "Velox Download Manager"
#define AppShortName "Velox"
#define AppPublisher "Geek-Cheth"
#define AppURL "https://github.com/Geek-Cheth/Velox-Download-Manager"
#define AppExeName "dlm-windows-amd64.exe"

[Setup]
AppId={{9F6B4E2A-4D7C-4F18-9A61-7C3E8B52D419}
AppName={#AppName}
AppVersion={#AppVersion}
AppVerName={#AppName} {#AppVersion}
AppPublisher={#AppPublisher}
AppPublisherURL={#AppURL}
AppSupportURL={#AppURL}/issues
AppUpdatesURL={#AppURL}/releases
DefaultDirName={localappdata}\Programs\{#AppShortName}
DefaultGroupName={#AppName}
AllowNoIcons=yes
LicenseFile=..\LICENSE
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputDir=..\dist
OutputBaseFilename=Velox-Setup-{#AppVersion}
SetupIconFile=velox.ico
UninstallDisplayIcon={app}\velox.ico
UninstallDisplayName={#AppName}
Compression=lzma2/max
SolidCompression=yes
WizardStyle=modern
CloseApplications=yes
DisableProgramGroupPage=yes

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"

[Files]
Source: "..\dist\{#AppExeName}"; DestDir: "{app}"; Flags: ignoreversion
Source: "velox.ico"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\LICENSE"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\GO-LICENSE"; DestDir: "{app}"; Flags: ignoreversion
Source: "setup-extension.html"; DestDir: "{app}"; Flags: ignoreversion; AfterInstall: WriteExtensionGuidePath
Source: "..\extension\*"; DestDir: "{app}\extension"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\{#AppName}"; Filename: "{app}\{#AppExeName}"; Parameters: "--open"; WorkingDir: "{app}"; IconFilename: "{app}\velox.ico"; Flags: runminimized
Name: "{group}\Connect Chrome or Brave Extension"; Filename: "{app}\setup-extension.html"; IconFilename: "{app}\velox.ico"
Name: "{group}\Open Extension Folder"; Filename: "{app}\extension"
Name: "{group}\Uninstall {#AppName}"; Filename: "{uninstallexe}"
Name: "{autodesktop}\{#AppName}"; Filename: "{app}\{#AppExeName}"; Parameters: "--open"; WorkingDir: "{app}"; IconFilename: "{app}\velox.ico"; Tasks: desktopicon; Flags: runminimized

[Run]
Filename: "{app}\{#AppExeName}"; Parameters: "--install"; StatusMsg: "Registering browser Native Messaging host (Chrome, Brave, Edge)..."; Flags: runhidden waituntilterminated
Filename: "{app}\{#AppExeName}"; Parameters: "--open"; Description: "Launch {#AppName}"; Flags: nowait postinstall skipifsilent runminimized
Filename: "{app}\setup-extension.html"; Description: "Open guided Chrome / Brave extension setup (recommended)"; Flags: shellexec nowait postinstall skipifsilent
Filename: "explorer.exe"; Parameters: """{app}\extension"""; Description: "Open extension folder in File Explorer"; Flags: nowait postinstall unchecked skipifsilent

[UninstallRun]
Filename: "{app}\{#AppExeName}"; Parameters: "--uninstall"; RunOnceId: "UnregisterVeloxNMH"; Flags: runhidden waituntilterminated

[Code]
procedure StopRunningVelox;
var
  ResultCode: Integer;
begin
  Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /IM {#AppExeName}', '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  StopRunningVelox;
  Result := '';
end;

function InitializeUninstall(): Boolean;
begin
  StopRunningVelox;
  Result := True;
end;

function EscapeHtml(const S: string): string;
begin
  Result := S;
  StringChangeEx(Result, '&', '&amp;', True);
  StringChangeEx(Result, '<', '&lt;', True);
  StringChangeEx(Result, '>', '&gt;', True);
  StringChangeEx(Result, '"', '&quot;', True);
end;

procedure WriteExtensionGuidePath;
var
  GuideFile: string;
  ExtDir: string;
  Lines: TArrayOfString;
  I: Integer;
begin
  GuideFile := ExpandConstant('{app}\setup-extension.html');
  ExtDir := EscapeHtml(ExpandConstant('{app}\extension'));
  if LoadStringsFromFile(GuideFile, Lines) then
  begin
    for I := 0 to GetArrayLength(Lines) - 1 do
    begin
      StringChangeEx(Lines[I], '__VELOX_EXTENSION_DIR__', ExtDir, True);
    end;
    SaveStringsToUTF8File(GuideFile, Lines, False);
  end;
end;
