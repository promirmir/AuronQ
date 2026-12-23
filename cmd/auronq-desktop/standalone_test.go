package main
import (
 "os"
 "path/filepath"
 "testing"
 aq "auronq/internal/auronq"
)
func TestIsolatedBlockImport(t *testing.T) {
 dir:=t.TempDir()
 dest:=filepath.Join(dir,"blocks")
 var count int
 record:=func(step string,n,total int){if step=="copy"{count=n}}
 if err:=stageBlocks(filepath.Join(dir,"absent"),dest,record);err!=nil{t.Fatal(err)}
 for _,name:=range []string{"000000000000.json","000000000001.json","wallet.json","snapshot.json"}{
 if err:=os.WriteFile(filepath.Join(dir,name),[]byte("test"),0600);err!=nil{t.Fatal(err)}
 }
 if err:=stageBlocks(dir,dest,record);err!=nil{t.Fatal(err)}
 fs,err:=os.ReadDir(dest)
 if err!=nil||len(fs)!=2||count!=2{t.Fatal(fs,count,err)}
 if err:=os.Remove(filepath.Join(dir,"000000000000.json"));err!=nil{t.Fatal(err)}
 if err:=stageBlocks(dir,dest,record);err!=nil{t.Fatal(err)}
 if err:=stageBlocks(dir,filepath.Join(dir,"other"),record);err==nil{t.Fatal("gap not rejected")}
}
func TestStandaloneReplay(t *testing.T){
 dir:=t.TempDir()
 p:=filepath.Join(dir,"network.json")
 if err:=os.WriteFile(p,[]byte(testNetwork),0600);err!=nil{t.Fatal(err)}
 net,err:=aq.LoadNetwork(p)
 if err!=nil{t.Fatal(err)}
 if _,err:=aq.OpenChain(dir,net);err!=nil{t.Fatal(err)}
 var read,verified,saved bool
 _,err=aq.OpenChainWithProgress(dir,net,func(s string,n,total int){
 if s=="read"&&n==1&&total==1{read=true}
 if s=="verify"&&n==1&&total==1{verified=true}
 if s=="save"{saved=true}
 })
 if err!=nil||!read||!verified||!saved{t.Fatal(err,read,verified,saved)}
}
