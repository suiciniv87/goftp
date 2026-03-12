package main

import (
	"bufio"
	"crypto/subtle"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type User struct {
	Username string
	Password string
	HomeDir  string
}

type FTPServer struct {
	host       string
	port       string
	rootDir    string
	users      map[string]User
	running    bool
	listener   net.Listener
	clients    map[net.Conn]*ClientSession
	clientsMux sync.RWMutex
	logs       []string
	logsMux    sync.RWMutex
}

type ClientSession struct {
	conn            net.Conn
	addr            string
	username        string
	loggedIn        bool
	currentDir      string
	dataConn        net.Conn
	passiveListener net.Listener
	passivePort     int
	passiveHost     string
	transferType    string
	renameFrom      string
}

type WebData struct {
	Server  *FTPServer
	Status  string
	Clients []string
	Logs    []string
	Host    string
	Port    string
	RootDir string
}

func NewFTPServer(host, port, rootDir string) *FTPServer {
	os.MkdirAll(rootDir, 0755)

	server := &FTPServer{
		host:    host,
		port:    port,
		rootDir: rootDir,
		users:   make(map[string]User),
		clients: make(map[net.Conn]*ClientSession),
		logs:    make([]string, 0),
	}

	// Add default admin user
	server.users["admin"] = User{
		Username: "admin",
		Password: "admin", // In production, use a hashed password
		HomeDir:  rootDir,
	}

	return server
}

func (s *FTPServer) addLog(message string) {
	s.logsMux.Lock()
	defer s.logsMux.Unlock()

	timestamp := time.Now().Format("2006-01-02 15:04:05")
	logEntry := fmt.Sprintf("[%s] %s", timestamp, message)
	s.logs = append(s.logs, logEntry)

	if len(s.logs) > 1000 {
		s.logs = s.logs[len(s.logs)-1000:]
	}

	fmt.Printf("%s\n", logEntry)
}

func (s *FTPServer) addClient(conn net.Conn) *ClientSession {
	s.clientsMux.Lock()
	defer s.clientsMux.Unlock()

	session := &ClientSession{
		conn:            conn,
		addr:            conn.RemoteAddr().String(),
		username:        "",
		loggedIn:        false,
		currentDir:      "/",
		transferType:    "A",
		passiveListener: nil,
	}

	s.clients[conn] = session
	s.addLog(fmt.Sprintf("Cliente conectado: %s", conn.RemoteAddr().String()))
	return session
}

func (s *FTPServer) removeClient(conn net.Conn) {
	s.clientsMux.Lock()
	defer s.clientsMux.Unlock()

	if session, exists := s.clients[conn]; exists {
		if session.dataConn != nil {
			session.dataConn.Close()
		}
		s.addLog(fmt.Sprintf("Cliente desconectado: %s", session.addr))
		delete(s.clients, conn)
	}
}

func (s *FTPServer) getClientList() []string {
	s.clientsMux.RLock()
	defer s.clientsMux.RUnlock()

	clients := make([]string, 0, len(s.clients))
	for _, session := range s.clients {
		status := "Conectado"
		if session.loggedIn {
			status = "Logado (" + session.username + ")"
		}
		clients = append(clients, fmt.Sprintf("%s - %s", session.addr, status))
	}
	return clients
}

func (s *FTPServer) getLogs() []string {
	s.logsMux.RLock()
	defer s.logsMux.RUnlock()

	logs := make([]string, len(s.logs))
	for i, log := range s.logs {
		logs[len(s.logs)-1-i] = log
	}
	return logs
}

func (s *FTPServer) authenticateUser(username, password string) bool {
	user, exists := s.users[username]
	if !exists {
		return false
	}

	return subtle.ConstantTimeCompare([]byte(user.Password), []byte(password)) == 1
}

func (s *FTPServer) getUserHomeDir(username string) string {
	if user, exists := s.users[username]; exists {
		if user.HomeDir != "" {
			return user.HomeDir
		}
	}
	return s.rootDir
}

func (s *FTPServer) resolvePath(session *ClientSession, path string) (string, error) {
	cleanPath := filepath.Clean(path)

	if strings.HasPrefix(cleanPath, "/") {
		if session.username != "" {
			userHome := s.getUserHomeDir(session.username)
			relPath := strings.TrimPrefix(cleanPath, "/")
			return filepath.Join(userHome, relPath), nil
		}
		relPath := strings.TrimPrefix(cleanPath, "/")
		return filepath.Join(s.rootDir, relPath), nil
	}

	if session.username != "" {
		userHome := s.getUserHomeDir(session.username)
		return filepath.Join(userHome, session.currentDir, cleanPath), nil
	}

	return filepath.Join(s.rootDir, session.currentDir, cleanPath), nil
}

func (s *FTPServer) Start() error {
	addr := s.host + ":" + s.port
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	s.listener = listener
	s.running = true
	s.addLog(fmt.Sprintf("Servidor FTP iniciado em %s", addr))

	go s.acceptConnections()
	return nil
}

func (s *FTPServer) Stop() {
	s.running = false
	if s.listener != nil {
		s.listener.Close()
	}

	s.clientsMux.Lock()
	for conn, session := range s.clients {
		if session.dataConn != nil {
			session.dataConn.Close()
		}
		if session.passiveListener != nil {
			session.passiveListener.Close()
		}
		conn.Close()
	}
	s.clientsMux.Unlock()

	s.addLog("Servidor FTP parado")
}

func (s *FTPServer) acceptConnections() {
	for s.running {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.running {
				s.addLog(fmt.Sprintf("Erro ao aceitar conexão: %v", err))
			}
			break
		}

		go s.handleClient(conn)
	}
}

func (s *FTPServer) handleClient(conn net.Conn) {
	defer conn.Close()
	session := s.addClient(conn)
	defer s.removeClient(conn)

	conn.Write([]byte("220 Bem-vindo ao Servidor FTP em Go\r\n"))

	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}

		line = strings.TrimSpace(line)
		parts := strings.SplitN(line, " ", 2)
		command := strings.ToUpper(parts[0])
		param := ""
		if len(parts) > 1 {
			param = parts[1]
		}

		s.addLog(fmt.Sprintf("Comando recebido de %s: %s", session.addr, line))

		switch command {
		case "USER":
			if param != "" {
				session.username = param
				writer.WriteString("331 Nome de usuário OK, precisa de senha\r\n")
			} else {
				writer.WriteString("501 Sintaxe: USER <nome_usuario>\r\n")
			}

		case "PASS":
			if session.username == "" {
				writer.WriteString("503 Precisa do comando USER primeiro\r\n")
			} else {
				if s.authenticateUser(session.username, param) {
					session.loggedIn = true
					session.currentDir = "/"
					writer.WriteString("230 Login bem-sucedido\r\n")
					s.addLog(fmt.Sprintf("Usuário %s logado", session.username))
				} else {
					writer.WriteString("530 Nome de usuário ou senha inválidos\r\n")
					session.username = ""
				}
			}

		case "QUIT":
			writer.WriteString("221 Adeus\r\n")
			writer.Flush()
			return

		case "PWD":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else {
				writer.WriteString(fmt.Sprintf("257 \"%s\" é o diretório atual\r\n", session.currentDir))
			}

		case "LIST":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else {
				s.handleList(writer, session)
			}

		case "CWD":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else if param != "" {
				newPath, err := s.resolvePath(session, param)
				if err != nil {
					writer.WriteString("550 Caminho inválido\r\n")
				} else {
					if info, err := os.Stat(newPath); err == nil && info.IsDir() {
						if strings.HasPrefix(param, "/") {
							session.currentDir = param
						} else if param == ".." {
							if session.currentDir != "/" {
								dirs := strings.Split(strings.Trim(session.currentDir, "/"), "/")
								if len(dirs) > 0 {
									dirs = dirs[:len(dirs)-1]
									if len(dirs) == 0 {
										session.currentDir = "/"
									} else {
										session.currentDir = "/" + strings.Join(dirs, "/")
									}
								} else {
									session.currentDir = "/"
								}
							}
						} else {
							if session.currentDir == "/" {
								session.currentDir = "/" + param
							} else {
								session.currentDir = session.currentDir + "/" + param
							}
						}
						writer.WriteString(fmt.Sprintf("250 Diretório alterado para %s\r\n", session.currentDir))
					} else {
						writer.WriteString("550 Diretório não encontrado\r\n")
					}
				}
			} else {
				writer.WriteString("501 Sintaxe: CWD <diretorio>\r\n")
			}

		case "TYPE":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else {
				if param == "A" || param == "I" {
					session.transferType = param
					if param == "A" {
						writer.WriteString("200 Tipo definido para ASCII\r\n")
					} else {
						writer.WriteString("200 Tipo definido para Binário\r\n")
					}
				} else {
					writer.WriteString("504 Tipo não suportado\r\n")
				}
			}

		case "SYST":
			writer.WriteString("215 UNIX Type: L8\r\n")

		case "PASV":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else {
				if session.dataConn != nil {
					session.dataConn.Close()
					session.dataConn = nil
				}

				listener, err := net.Listen("tcp", ":0")
				if err != nil {
					writer.WriteString("425 Não foi possível abrir conexão de dados\r\n")
				} else {
					addr := listener.Addr().(*net.TCPAddr)
					session.passivePort = addr.Port
					session.passiveHost = "127.0.0.1"

					ipParts := strings.Split(session.passiveHost, ".")
					portHigh := session.passivePort / 256
					portLow := session.passivePort % 256
					response := fmt.Sprintf("227 Entrando em modo passivo (%s,%s,%s,%s,%d,%d)\r\n",
						ipParts[0], ipParts[1], ipParts[2], ipParts[3],
						portHigh, portLow)
					writer.WriteString(response)

					session.passiveListener = listener
				}
			}

		case "STOR":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else if param == "" {
				writer.WriteString("501 Sintaxe: STOR <nome_arquivo>\r\n")
			} else {
				s.handleStore(writer, session, param)
			}

		case "RETR":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else if param == "" {
				writer.WriteString("501 Sintaxe: RETR <nome_arquivo>\r\n")
			} else {
				s.handleRetrieve(writer, session, param)
			}

		case "MKD":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else if param == "" {
				writer.WriteString("501 Sintaxe: MKD <nome_diretorio>\r\n")
			} else {
				fullPath, err := s.resolvePath(session, param)
				if err != nil {
					writer.WriteString("550 Caminho inválido\r\n")
				} else {
					err := os.MkdirAll(fullPath, 0755)
					if err != nil {
						writer.WriteString("550 Falha ao criar diretório\r\n")
					} else {
						writer.WriteString(fmt.Sprintf("257 Diretório \"%s\" criado\r\n", param))
					}
				}
			}

		case "DELE":
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else if param == "" {
				writer.WriteString("501 Sintaxe: DELE <nome_arquivo>\r\n")
			} else {
				fullPath, err := s.resolvePath(session, param)
				if err != nil {
					writer.WriteString("550 Caminho inválido\r\n")
				} else {
					err := os.Remove(fullPath)
					if err != nil {
						writer.WriteString("550 Falha ao deletar arquivo\r\n")
					} else {
						writer.WriteString("250 Arquivo deletado com sucesso\r\n")
					}
				}
			}

		case "RNFR": // Rename From
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else if param == "" {
				writer.WriteString("501 Sintaxe: RNFR <nome_arquivo>\r\n")
			} else {
				session.renameFrom = param
				writer.WriteString("350 Pronto para renomear\r\n")
			}

		case "RNTO": // Rename To
			if !session.loggedIn {
				writer.WriteString("530 Não logado\r\n")
			} else if param == "" {
				writer.WriteString("501 Sintaxe: RNTO <novo_nome>\r\n")
			} else if session.renameFrom == "" {
				writer.WriteString("503 Use RNFR primeiro\r\n")
			} else {
				fromPath, err1 := s.resolvePath(session, session.renameFrom)
				toPath, err2 := s.resolvePath(session, param)

				if err1 != nil || err2 != nil {
					writer.WriteString("550 Caminho inválido\r\n")
				} else {
					err := os.Rename(fromPath, toPath)
					if err != nil {
						writer.WriteString("550 Falha ao renomear arquivo\r\n")
					} else {
						writer.WriteString("250 Arquivo renomeado com sucesso\r\n")
					}
				}
				session.renameFrom = ""
			}

		default:
			writer.WriteString("502 Comando não implementado\r\n")
		}

		writer.Flush()
	}
}

func (s *FTPServer) handleList(writer *bufio.Writer, session *ClientSession) {
	if session.passiveListener == nil {
		writer.WriteString("425 Use PASV primeiro\r\n")
		return
	}

	writer.WriteString("150 Abrindo conexão de dados\r\n")
	writer.Flush()

	dataConn, err := session.passiveListener.Accept()
	if err != nil {
		writer.WriteString("425 Falha na conexão de dados\r\n")
		session.passiveListener.Close()
		session.passiveListener = nil
		return
	}

	session.passiveListener.Close()
	session.passiveListener = nil

	fullPath, err := s.resolvePath(session, "")
	if err != nil {
		writer.WriteString("550 Falha ao ler diretório\r\n")
		dataConn.Close()
		return
	}

	entries, err := os.ReadDir(fullPath)
	if err != nil {
		writer.WriteString("550 Falha ao ler diretório\r\n")
		dataConn.Close()
		return
	}

	for _, entry := range entries {
		line := fmt.Sprintf("%s\r\n", entry.Name())
		dataConn.Write([]byte(line))
	}

	dataConn.Close()
	writer.WriteString("226 Transferência concluída\r\n")
}

func (s *FTPServer) handleStore(writer *bufio.Writer, session *ClientSession, filename string) {
	if session.passiveListener == nil {
		writer.WriteString("425 Use PASV primeiro\r\n")
		return
	}

	writer.WriteString("150 Abrindo conexão de dados para upload\r\n")
	writer.Flush()

	dataConn, err := session.passiveListener.Accept()
	if err != nil {
		writer.WriteString("425 Falha na conexão de dados\r\n")
		session.passiveListener.Close()
		session.passiveListener = nil
		return
	}

	session.passiveListener.Close()
	session.passiveListener = nil

	fullPath, err := s.resolvePath(session, filename)
	if err != nil {
		writer.WriteString("550 Caminho inválido\r\n")
		dataConn.Close()
		return
	}

	file, err := os.Create(fullPath)
	if err != nil {
		writer.WriteString("550 Falha ao criar arquivo\r\n")
		dataConn.Close()
		return
	}
	defer file.Close()

	_, err = io.Copy(file, dataConn)
	if err != nil {
		writer.WriteString("550 Erro durante o upload\r\n")
		dataConn.Close()
		return
	}

	dataConn.Close()
	writer.WriteString("226 Upload concluído\r\n")
	s.addLog(fmt.Sprintf("Arquivo %s enviado com sucesso por %s", filename, session.username))
}

func (s *FTPServer) handleRetrieve(writer *bufio.Writer, session *ClientSession, filename string) {
	if session.passiveListener == nil {
		writer.WriteString("425 Use PASV primeiro\r\n")
		return
	}

	dataConn, err := session.passiveListener.Accept()
	if err != nil {
		writer.WriteString("425 Falha na conexão de dados\r\n")
		session.passiveListener.Close()
		session.passiveListener = nil
		return
	}

	session.passiveListener.Close()
	session.passiveListener = nil

	fullPath, err := s.resolvePath(session, filename)
	if err != nil {
		writer.WriteString("550 Caminho inválido\r\n")
		dataConn.Close()
		return
	}

	file, err := os.Open(fullPath)
	if err != nil {
		writer.WriteString("550 Arquivo não encontrado\r\n")
		dataConn.Close()
		return
	}
	defer file.Close()

	writer.WriteString("150 Abrindo conexão de dados para download\r\n")
	writer.Flush()

	_, err = io.Copy(dataConn, file)
	if err != nil {
		writer.WriteString("550 Erro durante o download\r\n")
		dataConn.Close()
		return
	}

	dataConn.Close()
	writer.WriteString("226 Download concluído\r\n")
	s.addLog(fmt.Sprintf("Arquivo %s baixado com sucesso por %s", filename, session.username))
}

const htmlTemplate = `
<!DOCTYPE html>
<html>
<head>
    <title>Servidor FTP em Go</title>
    <meta charset="UTF-8">
    <style>
        body { font-family: Arial, sans-serif; margin: 20px; background-color: #f5f5f5; }
        .container { max-width: 1200px; margin: 0 auto; }
        .header { background-color: #2c3e50; color: white; padding: 20px; border-radius: 5px; margin-bottom: 20px; }
        .panel { background-color: white; padding: 20px; border-radius: 5px; box-shadow: 0 2px 5px rgba(0,0,0,0.1); margin-bottom: 20px; }
        .form-group { margin-bottom: 15px; }
        label { display: block; margin-bottom: 5px; font-weight: bold; }
        input[type="text"] { width: 100%; padding: 8px; border: 1px solid #ddd; border-radius: 4px; box-sizing: border-box; }
        button { background-color: #3498db; color: white; padding: 10px 20px; border: none; border-radius: 4px; cursor: pointer; margin-right: 10px; margin-bottom: 10px; }
        button:hover { background-color: #2980b9; }
        button.stop { background-color: #e74c3c; }
        button.stop:hover { background-color: #c0392b; }
        button.test { background-color: #9b59b6; }
        button.test:hover { background-color: #8e44ad; }
        .status-running { color: #27ae60; font-weight: bold; }
        .status-stopped { color: #e74c3c; font-weight: bold; }
        .clients, .logs { max-height: 300px; overflow-y: auto; }
        .client-item, .log-item { padding: 5px; border-bottom: 1px solid #eee; }
        .log-item { font-family: monospace; font-size: 12px; }
        .grid { display: grid; grid-template-columns: 1fr 1fr; gap: 20px; }
        @media (max-width: 768px) { .grid { grid-template-columns: 1fr; } }
        .instructions { background-color: #fff3cd; border: 1px solid #ffeaa7; border-radius: 5px; padding: 15px; margin: 20px 0; }
        .instructions h3 { margin-top: 0; color: #856404; }
        .instructions ul { margin: 10px 0; }
        .instructions li { margin: 5px 0; }
    </style>
</head>
<body>
    <div class="container">
        <div class="header">
            <h1>Servidor FTP em Go</h1>
        </div>
        
        <div class="instructions">
            <h3>Instruções para Upload/Download:</h3>
            <ul>
                <li><strong>Conecte-se:</strong> ftp localhost 2121</li>
                <li><strong>Login:</strong> Qualquer usuário/senha (ex: user/123)</li>
                <li><strong>Upload:</strong> Use "put nome_arquivo" no cliente FTP</li>
                <li><strong>Download:</strong> Use "get nome_arquivo" no cliente FTP</li>
                <li><strong>Listar:</strong> Use "ls" ou "dir"</li>
            </ul>
        </div>
        
        <div class="panel">
            <h2>Configuração do Servidor</h2>
            <form method="POST" action="/control">
                <div class="form-group">
                    <label>Host:</label>
                    <input type="text" name="host" value="{{.Host}}" required>
                </div>
                <div class="form-group">
                    <label>Porta:</label>
                    <input type="text" name="port" value="{{.Port}}" required>
                </div>
                <div class="form-group">
                    <label>Diretório Root:</label>
                    <input type="text" name="rootDir" value="{{.RootDir}}" required>
                </div>
                <button type="submit" name="action" value="start" {{if eq .Status "running"}}disabled{{end}}>Iniciar Servidor</button>
                <button type="submit" name="action" value="stop" {{if eq .Status "stopped"}}disabled{{end}} class="stop">Parar Servidor</button>
            </form>
        </div>
        
        <div class="grid">
            <div class="panel">
                <h2>Status do Servidor</h2>
                <p>Status: <span class="{{if eq .Status "running"}}status-running{{else}}status-stopped{{end}}">
                    {{if eq .Status "running"}}Em Execução{{else}}Parado{{end}}
                </span></p>
                <p>Host: {{.Host}}</p>
                <p>Porta: {{.Port}}</p>
                <p>Diretório Root: {{.RootDir}}</p>
            </div>
            
            <div class="panel">
                <h2>Clientes Conectados ({{len .Clients}})</h2>
                <div class="clients">
                    {{if .Clients}}
                        {{range .Clients}}
                            <div class="client-item">{{.}}</div>
                        {{end}}
                    {{else}}
                        <p>Nenhum cliente conectado</p>
                    {{end}}
                </div>
            </div>
        </div>
        
        <div class="panel">
            <h2>Logs do Servidor</h2>
            <div class="logs">
                {{if .Logs}}
                    {{range .Logs}}
                        <div class="log-item">{{.}}</div>
                    {{end}}
                {{else}}
                    <p>Nenhum log disponível</p>
                {{end}}
            </div>
        </div>
    </div>
    
    <script>
        // Auto-refresh a cada 2 segundos
        setTimeout(function(){
            window.location.reload();
        }, 2000);
    </script>
</body>
</html>
`

var server *FTPServer
var tmpl *template.Template

func homeHandler(w http.ResponseWriter, r *http.Request) {
	status := "stopped"
	if server.running {
		status = "running"
	}

	data := WebData{
		Server:  server,
		Status:  status,
		Clients: server.getClientList(),
		Logs:    server.getLogs(),
		Host:    server.host,
		Port:    server.port,
		RootDir: server.rootDir,
	}

	tmpl.Execute(w, data)
}

func controlHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		host := r.FormValue("host")
		port := r.FormValue("port")
		rootDir := r.FormValue("rootDir")
		action := r.FormValue("action")

		switch action {
		case "start":
			if !server.running {
				server.host = host
				server.port = port
				server.rootDir = rootDir
				os.MkdirAll(rootDir, 0755)

				err := server.Start()
				if err != nil {
					server.addLog(fmt.Sprintf("Erro ao iniciar servidor: %v", err))
				}
			}
		case "stop":
			if server.running {
				server.Stop()
			}
		}
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func main() {
	server = NewFTPServer("localhost", "2121", "./ftp_root")

	var err error
	tmpl, err = template.New("index").Parse(htmlTemplate)
	if err != nil {
		log.Fatal("Erro ao compilar template:", err)
	}

	http.HandleFunc("/", homeHandler)
	http.HandleFunc("/control", controlHandler)

	fmt.Println("Servidor web iniciado em http://localhost:8081")
	log.Fatal(http.ListenAndServe(":8081", nil))
}
