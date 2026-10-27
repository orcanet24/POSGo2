package main

import (
	"database/sql"
	"fmt"
	_ "modernc.org/sqlite"
)

func main() {
	db, _ := sql.Open("sqlite", "./data/pos_test.db?_journal_mode=WAL")
	defer db.Close()

	var count int
	db.QueryRow("SELECT COUNT(*) FROM sales WHERE status='pending'").Scan(&count)
	fmt.Printf("Ventas pendientes: %d\n", count)

	rows, _ := db.Query("SELECT local_id, status, total FROM sales ORDER BY local_id")
	defer rows.Close()
	for rows.Next() {
		var id int
		var status string
		var total float64
		rows.Scan(&id, &status, &total)
		fmt.Printf("  #%d: %s $%.2f\n", id, status, total)
	}
}
